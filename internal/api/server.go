package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/formats"
	"github.com/thebigsasha/cloudedits/internal/handoff"
	"github.com/thebigsasha/cloudedits/internal/hlc"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/safefile"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
)

const (
	remoteLibraryProfile  = "chrome-local-parity/1"
	maxOpsBatch           = 100
	maxOpsBodyBytes       = 4 * 1024 * 1024
	maxRangeLimit         = 500
	maxCursorLimit        = 200
	maxEditThumbnailBytes = 4 * 1024 * 1024
	// MaxAuxChannelBytes caps uploaded auxiliary channel sidecars (16 MiB).
	MaxAuxChannelBytes   = sidecar.MaxAuxChannelBytes
	maxRenderBytes       = 64 * 1024 * 1024
	maxHandoffBytes      = 64 * 1024
	maxSmallJSONBytes    = 64 * 1024
	maxConcurrentStreams = 16

	// corsAllowHeaders lists every non-safelisted request header a browser
	// client may attach. A header missing here fails the CORS preflight, so
	// the request never reaches its handler.
	corsAllowHeaders = "Authorization, Content-Type, Range, If-Range, If-Match, If-None-Match, Idempotency-Key, " +
		"X-Content-SHA256, X-HDRT-Profile, X-HDRT-Source-Revision, X-HDRT-Edit-Revision, " +
		"X-HDRToys-Client, X-HDRToys-Image-Id, X-HDRToys-Render-Id, " +
		"X-HDRToys-Variant-Id, X-HDRToys-Channel, X-HDRToys-Filename, X-HDRToys-Schema-Version"
)

// Options configures a Remote Library HTTP API Server.
type Options struct {
	LibraryID     string
	LibraryName   string
	ScratchName   string
	PublicBaseURL string
	EditorBaseURL string
	// AllowedOrigins lists additional browser origins permitted to call the
	// API besides EditorBaseURL and PublicBaseURL (see newOriginPolicy).
	AllowedOrigins []string
	Index          *index.Index
	Thumbs         *thumb.Service
	Handoffs       *handoff.Store
	// Gate authenticates every request. Nil means a loopback-only Gate with
	// no access provider (ModeNone).
	Gate       *auth.Gate
	Authorizer auth.Authorizer
	Clock      *hlc.Clock
	Storage    StorageOptions
}

// Server serves the hdr.toys Remote Library HTTP API v1.
type Server struct {
	opts          Options
	idx           *index.Index
	thumbs        *thumb.Service
	handoffs      *handoff.Store
	gate          *auth.Gate
	authz         auth.Authorizer
	clock         *hlc.Clock
	v1Clock       *hlc.Clock
	v1Seed        sync.Once
	origins       *originPolicy
	streamSem     chan struct{}
	activeStreams atomic.Int64
	storageMu     sync.RWMutex
	storage       StorageOptions
	updateStatus  map[string]any
	ingest        *ingestState
	exports       *exportManager
	inference     *inferenceManager
	combine       *combineManager
	routes        []RouteSpec
	mux           *http.ServeMux
	handler       http.Handler
}

// New constructs and validates the HTTP Server, failing closed on any
// misconfigured RouteSpec.
func New(opts Options) (*Server, error) {
	if opts.Index == nil {
		return nil, errors.New("api.New requires Index")
	}
	if opts.LibraryName == "" {
		opts.LibraryName = "Cloud Library"
	}
	if opts.LibraryID == "" {
		opts.LibraryID = "cloudedits"
	}
	if opts.EditorBaseURL == "" {
		opts.EditorBaseURL = "https://hdr.toys"
	}
	if opts.Thumbs == nil {
		opts.Thumbs = thumb.NewService("", 0)
	}
	if opts.Handoffs == nil {
		opts.Handoffs = handoff.NewStore(5 * time.Minute)
	}
	if opts.Authorizer == nil {
		opts.Authorizer = auth.DefaultAuthorizer{}
	}
	if opts.Gate == nil {
		opts.Gate = auth.NewGate(auth.PeerIdentity{AllowLoopback: true}, nil, nil)
	}
	if opts.Clock == nil {
		opts.Clock = hlc.NewClock("cloudedits", nil)
	}

	allowed := append(editorOriginEntries(opts.EditorBaseURL), opts.PublicBaseURL)
	allowed = append(allowed, opts.AllowedOrigins...)
	origins, err := newOriginPolicy(allowed...)
	if err != nil {
		return nil, err
	}
	if origins.any && opts.Gate.UsesAmbientIdentity() {
		return nil, errors.New(`allowed origin "*" needs --require-token: while tailnet or loopback identity is trusted, any web page could use it; list origins explicitly instead`)
	}

	s := &Server{
		opts:      opts,
		origins:   origins,
		idx:       opts.Index,
		thumbs:    opts.Thumbs,
		handoffs:  opts.Handoffs,
		gate:      opts.Gate,
		authz:     opts.Authorizer,
		clock:     opts.Clock,
		v1Clock:   hlc.NewClock("v1", func() time.Time { return time.UnixMilli(1) }),
		streamSem: make(chan struct{}, maxConcurrentStreams),
		storage: StorageOptions{
			ImportDir:        opts.Storage.ImportDir,
			ExportDir:        opts.Storage.ExportDir,
			ExportCommand:    append([]string(nil), opts.Storage.ExportCommand...),
			InferenceCommand: append([]string(nil), opts.Storage.InferenceCommand...),
			CombineCommand:   append([]string(nil), opts.Storage.CombineCommand...),
			Models:           cloneModelsConfig(opts.Storage.Models),
			DataDir:          opts.Storage.DataDir,
		},
		ingest:    newIngestState(),
		exports:   newExportManager(),
		inference: newInferenceManager(),
		combine:   newCombineManager(),
	}
	s.hydrateExportJobs()
	s.hydrateInferenceJobs()

	routes := s.coreRoutes()
	routes = append(routes, s.extraRoutes()...)
	if err := ValidateRoutes(routes, extraModeEnabled); err != nil {
		return nil, err
	}
	s.routes = routes

	mux := http.NewServeMux()
	for _, spec := range routes {
		specCopy := spec
		mux.HandleFunc(specCopy.Method+" "+specCopy.Pattern, s.wrapRoute(specCopy))
	}
	mux.HandleFunc("/", s.handleFallback)
	s.mux = mux
	s.handler = s.withHeadersLaw(mux)
	return s, nil
}

func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/__dev/") {
		writeAPIError(w, http.StatusNotFound, "not-found", "not found")
		return
	}
	writeAPIError(w, http.StatusNotImplemented, "unsupported-capability", "unsupported capability")
}

// HasTestRoutes reports whether this binary was compiled with the dev_apis
// build tag and therefore serves the destructive /__dev/* test endpoints.
func HasTestRoutes() bool { return extraModeEnabled }

// Routes returns a copy of the registered declarative RouteSpecs.
func (s *Server) Routes() []RouteSpec {
	out := make([]RouteSpec, len(s.routes))
	copy(out, s.routes)
	return out
}

// ServeHTTP dispatches HTTP requests through the Headers Law wrapper and router.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// SetUpdateStatus sets the auto-update status surfaced under
// /capabilities.caps.autoUpdate. Pass nil to omit it.
func (s *Server) SetUpdateStatus(st map[string]any) {
	s.storageMu.Lock()
	if st == nil {
		s.updateStatus = nil
	} else {
		cp := make(map[string]any, len(st))
		for k, v := range st {
			cp[k] = v
		}
		s.updateStatus = cp
	}
	s.storageMu.Unlock()
}

func (s *Server) getUpdateStatus() map[string]any {
	s.storageMu.RLock()
	defer s.storageMu.RUnlock()
	if s.updateStatus == nil {
		return nil
	}
	cp := make(map[string]any, len(s.updateStatus))
	for k, v := range s.updateStatus {
		cp[k] = v
	}
	return cp
}

func (s *Server) coreRoutes() []RouteSpec {
	return []RouteSpec{
		{Method: http.MethodGet, Pattern: "/{$}", Auth: auth.AuthPublic, ResourceScope: auth.ScopeNone, SLOBudgetMs: 2, Handler: s.handleRoot},
		{Method: http.MethodGet, Pattern: "/open", Auth: auth.AuthPublic, ResourceScope: auth.ScopeNone, SLOBudgetMs: 2, Handler: s.handleOpenRedirect},
		{Method: http.MethodGet, Pattern: "/h/{id}", Auth: auth.AuthPublic, ResourceScope: auth.ScopeNone, SLOBudgetMs: 2, Handler: s.handleHandoffRedirect},
		{Method: http.MethodGet, Pattern: "/capabilities", Auth: auth.AuthPublic, ResourceScope: auth.ScopeNone, SLOBudgetMs: 2, Handler: s.handleCapabilities},
		{Method: http.MethodPost, Pattern: auth.SessionExchangePath, Auth: auth.AuthSessionExchange, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 30, Handler: s.handleAuthSession},

		{Method: http.MethodGet, Pattern: "/assets/count", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleAssetsCount},
		{Method: http.MethodGet, Pattern: "/assets/facets", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleAssetsFacets},
		{Method: http.MethodGet, Pattern: "/assets/range", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 12, Handler: s.handleAssetsRange},
		{Method: http.MethodGet, Pattern: "/assets", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 8, Handler: s.handleAssetsList},
		{Method: http.MethodGet, Pattern: "/assets/{id}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 3, Handler: s.handleAssetGet},
		{Method: http.MethodGet, Pattern: "/assets/{id}/blob", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleAssetBlob},
		{Method: http.MethodGet, Pattern: "/assets/{id}/file", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleAssetBlob},
		{Method: http.MethodGet, Pattern: "/assets/{id}/recipe", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleAssetRecipe},
		{Method: http.MethodPost, Pattern: "/assets/{id}/rating", Auth: auth.AuthAuthenticated, Permission: auth.PermEditsWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 30, Handler: s.handlePostRating},
		{Method: http.MethodGet, Pattern: "/assets/{id}/variants", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleAssetVariants},
		{Method: http.MethodGet, Pattern: "/assets/{id}/variants/{variantId}/recipe", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleVariantRecipe},
		{Method: http.MethodDelete, Pattern: "/assets/{id}/variants/{variantId}", Auth: auth.AuthAuthenticated, Permission: auth.PermVariantsWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 30, Handler: s.handleDeleteVariant},
		{Method: http.MethodPut, Pattern: "/assets/{id}/edit-thumbnail", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 10, Handler: s.handlePutEditThumbnail},
		{Method: http.MethodGet, Pattern: "/assets/{id}/aux/{channel}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleGetAuxChannel},
		{Method: http.MethodPut, Pattern: "/assets/{id}/aux/{channel}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 30, Handler: s.handlePutAuxChannel},
		{Method: http.MethodDelete, Pattern: "/assets/{id}/aux/{channel}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 20, Handler: s.handleDeleteAuxChannel},
		{Method: http.MethodGet, Pattern: "/assets/{id}/artifacts", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 6, Handler: s.handleListAssetArtifacts},
		{Method: http.MethodHead, Pattern: "/assets/{id}/artifacts/{artifact}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleHeadAssetArtifact},
		{Method: http.MethodGet, Pattern: "/assets/{id}/artifacts/{artifact}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 4, Handler: s.handleGetAssetArtifact},
		{Method: http.MethodPut, Pattern: "/assets/{id}/artifacts/{artifact}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 30, Handler: s.handlePutAssetArtifact},
		{Method: http.MethodDelete, Pattern: "/assets/{id}/artifacts/{artifact}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 20, Handler: s.handleDeleteAssetArtifact},
		{Method: http.MethodPost, Pattern: "/assets/{id}/renders", Auth: auth.AuthAuthenticated, Permission: auth.PermVariantsWrite, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 35, Handler: s.handlePostRender},
		{Method: http.MethodGet, Pattern: "/assets/{id}/renders", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeAsset, SLOBudgetMs: 5, Handler: s.handleListRenders},

		{Method: http.MethodPost, Pattern: "/ops", Auth: auth.AuthAuthenticated, Permission: auth.PermEditsWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 35, Handler: s.handlePostOps},
		{Method: http.MethodGet, Pattern: "/changes", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 8, Handler: s.handleChanges},

		{Method: http.MethodPost, Pattern: "/handoff", Auth: auth.AuthAuthenticated, Permission: auth.PermHandoffCreate, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleCreateHandoff},
		{Method: http.MethodGet, Pattern: "/handoff/{id}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleGetHandoff},

		{Method: http.MethodPost, Pattern: "/imports", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleCreateImport},
		{Method: http.MethodGet, Pattern: "/imports/{importId}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleGetImport},
		{Method: http.MethodPut, Pattern: "/imports/{importId}/items/{clientId}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 45, Handler: s.handlePutImportItem},
		{Method: http.MethodPut, Pattern: "/imports/{importId}/items/{clientId}/recipe", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handlePutImportRecipe},

		{Method: http.MethodPost, Pattern: "/exports/batch", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 10, Handler: s.handleCreateExportBatch},
		{Method: http.MethodGet, Pattern: "/exports", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleListExports},
		{Method: http.MethodGet, Pattern: "/exports/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleGetExport},
		{Method: http.MethodDelete, Pattern: "/exports/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleDeleteExport},
		{Method: http.MethodGet, Pattern: "/exports/{jobId}/events", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleExportEvents},
		{Method: http.MethodGet, Pattern: "/exports/{jobId}/items/{index}/file", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleGetExportItemFile},
		{Method: http.MethodGet, Pattern: "/exports/{jobId}/archive", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 8, Handler: s.handleGetExportArchive},

		{Method: http.MethodGet, Pattern: "/presets", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleListPresets},
		{Method: http.MethodGet, Pattern: "/presets/{presetId}", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleGetPreset},
		{Method: http.MethodPut, Pattern: "/presets/{presetId}", Auth: auth.AuthAuthenticated, Permission: auth.PermEditsWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 30, Handler: s.handlePutPreset},
		{Method: http.MethodDelete, Pattern: "/presets/{presetId}", Auth: auth.AuthAuthenticated, Permission: auth.PermEditsWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 20, Handler: s.handleDeletePreset},

		{Method: http.MethodGet, Pattern: "/blobs/cube", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleListCubeBlobs},
		{Method: http.MethodPost, Pattern: "/blobs/cube", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 30, Handler: s.handlePostCubeBlob},
		{Method: http.MethodHead, Pattern: "/blobs/cube/{sha256}", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleHeadCubeBlob},
		{Method: http.MethodGet, Pattern: "/blobs/cube/{sha256}", Auth: auth.AuthAuthenticated, Permission: auth.PermLibraryRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleGetCubeBlob},
		{Method: http.MethodPut, Pattern: "/blobs/cube/{sha256}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 30, Handler: s.handlePutCubeBlob},
		{Method: http.MethodDelete, Pattern: "/blobs/cube/{sha256}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 20, Handler: s.handleDeleteCubeBlob},

		{Method: http.MethodPost, Pattern: "/inference/depth", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 10, Handler: s.handleCreateDepthJob},
		{Method: http.MethodPost, Pattern: "/inference/denoise", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 10, Handler: s.handleCreateDenoiseJob},
		{Method: http.MethodGet, Pattern: "/inference/jobs", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleListInferenceJobs},
		{Method: http.MethodGet, Pattern: "/inference/jobs/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleGetInferenceJob},
		{Method: http.MethodDelete, Pattern: "/inference/jobs/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleDeleteInferenceJob},
		{Method: http.MethodGet, Pattern: "/inference/jobs/{jobId}/events", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleInferenceJobEvents},
		{Method: http.MethodGet, Pattern: "/inference/jobs/{jobId}/items/{index}/result", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleGetInferenceItemResult},

		{Method: http.MethodPost, Pattern: "/combine", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 10, Handler: s.handleCreateCombine},
		{Method: http.MethodGet, Pattern: "/combine/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 2, Handler: s.handleGetCombine},
		{Method: http.MethodDelete, Pattern: "/combine/{jobId}", Auth: auth.AuthAuthenticated, Permission: auth.PermMediaWrite, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleDeleteCombine},
		{Method: http.MethodGet, Pattern: "/combine/{jobId}/events", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 3, Handler: s.handleCombineEvents},
		{Method: http.MethodGet, Pattern: "/combine/{jobId}/result", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleGetCombineResult},
		{Method: http.MethodGet, Pattern: "/combine/{jobId}/depth", Auth: auth.AuthAuthenticated, Permission: auth.PermAssetRead, ResourceScope: auth.ScopeLibrary, SLOBudgetMs: 4, Handler: s.handleGetCombineDepth},
	}
}

// wrapRoute is the only place a route's auth policy is enforced: handlers
// never authenticate. Authenticated routes get the caller's Principal from
// the Gate and the Authorizer's verdict; the session exchange route gets the
// Gate's issued Session in its request context.
func (s *Server) wrapRoute(spec RouteSpec) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.preHandle(w, r) {
			return
		}
		switch spec.Auth {
		case auth.AuthPublic:
			spec.Handler(w, r)
		case auth.AuthAuthenticated:
			p, err := s.gate.Authenticate(r)
			if err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			resRef := auth.ResourceRef{
				LibraryID: s.opts.LibraryID,
				AssetID:   r.PathValue("id"),
			}
			if err := s.authz.Authorize(p, spec.Permission, spec.ResourceScope, resRef); err != nil {
				if errors.Is(err, auth.ErrUnauthorized) {
					writeError(w, http.StatusUnauthorized, "unauthorized")
					return
				}
				writeError(w, http.StatusForbidden, "forbidden")
				return
			}
			spec.Handler(w, r)
		case auth.AuthSessionExchange:
			sess, err := s.gate.Exchange(r)
			var ch *auth.Challenge
			if errors.As(err, &ch) {
				writeChallenge(w, s.gate.Provider().Mode(), ch)
				return
			}
			if err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			spec.Handler(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
		case auth.AuthDevOnly:
			if !auth.IsTrustedLoopbackRequest(r) {
				writeError(w, http.StatusForbidden, "loopback only")
				return
			}
			spec.Handler(w, r)
		default:
			writeError(w, http.StatusInternalServerError, "misconfigured route auth")
		}
	}
}

// sessionKey carries the Gate-issued auth.Session to the exchange handler.
type sessionKey struct{}

// writeChallenge serializes a provider challenge in the flat shape clients
// key on ({"error": "pin_required", ...}).
func writeChallenge(w http.ResponseWriter, mode auth.Mode, ch *auth.Challenge) {
	body := map[string]any{
		"error":      ch.Code,
		"message":    ch.Message,
		"authMethod": string(mode),
	}
	if sec := ch.RetryAfterSeconds(); sec > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		body["retryAfterSec"] = sec
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, ch.Status, body)
}

func (s *Server) withHeadersLaw(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Headers Law: apply CORP + nosniff on EVERY response (including
		// 206/304/4xx/5xx/OPTIONS), and CORS to every allowed origin.
		h := w.Header()
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Add("Vary", "Origin")
		if origin := r.Header.Get("Origin"); origin != "" {
			if !s.origins.allows(r, origin, s.gate.UsesAmbientIdentity()) {
				// Refuse before routing or authentication: callers are
				// authenticated by network position, so a foreign page must
				// not be able to borrow it (nor trigger preflight-free writes).
				h.Set("Server-Timing", formatServerTiming(start))
				writeAPIError(w, http.StatusForbidden, "origin-not-allowed", "origin not allowed")
				return
			}
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", corsAllowHeaders)
			h.Set("Access-Control-Expose-Headers", "Content-Disposition, Content-Range, Content-Length, ETag, X-Content-SHA256, X-HDRT-Source-Revision, X-HDRT-Tier-Source, X-HDRT-Aux-Channel, X-HDRT-Artifact, Server-Timing")
		}

		if r.Method == http.MethodOptions {
			if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
				h.Set("Access-Control-Allow-Private-Network", "true")
			}
			h.Set("Access-Control-Max-Age", "600")
			h.Set("Server-Timing", formatServerTiming(start))
			w.WriteHeader(http.StatusNoContent)
			return
		}

		tw := &timingResponseWriter{ResponseWriter: w, start: start}
		if hasInvalidTraversalPath(r) {
			writeAPIError(tw, http.StatusBadRequest, "invalid-path", "invalid request path")
			return
		}
		next.ServeHTTP(tw, r)
	})
}

func hasInvalidTraversalPath(r *http.Request) bool {
	candidates := [3]string{r.URL.Path, r.URL.RawPath, ""}
	if reqURI := r.RequestURI; reqURI != "" {
		if q := strings.IndexByte(reqURI, '?'); q >= 0 {
			reqURI = reqURI[:q]
		}
		candidates[2] = reqURI
	}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if strings.ContainsAny(raw, "\\\x00") {
			return true
		}
		lower := strings.ToLower(raw)
		if strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
			return true
		}
		for _, seg := range strings.Split(raw, "/") {
			if seg == ".." {
				return true
			}
			if unesc, err := url.PathUnescape(seg); err == nil {
				if unesc == ".." || strings.ContainsAny(unesc, "\\\x00") {
					return true
				}
				if strings.Contains(unesc, "/") {
					for _, sub := range strings.Split(unesc, "/") {
						if sub == ".." {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

type timingResponseWriter struct {
	http.ResponseWriter
	start       time.Time
	wroteHeader bool
}

func (tw *timingResponseWriter) WriteHeader(code int) {
	if !tw.wroteHeader {
		tw.Header().Set("Server-Timing", formatServerTiming(tw.start))
		tw.wroteHeader = true
	}
	tw.ResponseWriter.WriteHeader(code)
}

func (tw *timingResponseWriter) Write(p []byte) (int, error) {
	if !tw.wroteHeader {
		tw.WriteHeader(http.StatusOK)
	}
	return tw.ResponseWriter.Write(p)
}

func (tw *timingResponseWriter) Flush() {
	if f, ok := tw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func formatServerTiming(start time.Time) string {
	durMs := float64(time.Since(start).Microseconds()) / 1000.0
	return fmt.Sprintf("app;dur=%.2f", durMs)
}

func (s *Server) selfOrigin(r *http.Request) string {
	if s.opts.PublicBaseURL != "" {
		return strings.TrimRight(s.opts.PublicBaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1:8787"
	}
	return scheme + "://" + host
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html") {
		writeJSON(w, http.StatusOK, map[string]any{
			"service": "cloudedits",
			"library": map[string]string{
				"id":   s.opts.LibraryID,
				"name": s.opts.LibraryName,
			},
			"capabilities": s.selfOrigin(r) + "/capabilities",
		})
		return
	}
	target := strings.TrimRight(s.opts.EditorBaseURL, "/") + "/?gallery_api_url=" +
		url.QueryEscape(s.selfOrigin(r)) + "&gallery_name=" + url.QueryEscape(s.opts.LibraryName)
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleOpenRedirect(w http.ResponseWriter, r *http.Request) {
	q := url.Values{}
	q.Set("gallery_api_url", s.selfOrigin(r))
	q.Set("gallery_name", s.opts.LibraryName)
	if a := strings.TrimSpace(r.URL.Query().Get("a")); a != "" {
		q.Set("image_id", a)
	}
	target := strings.TrimRight(s.opts.EditorBaseURL, "/") + "/?" + q.Encode()
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleHandoffRedirect(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	q := url.Values{}
	q.Set("gallery_api_url", s.selfOrigin(r))
	q.Set("gallery_name", s.opts.LibraryName)
	if id != "" {
		q.Set("handoff", id)
	}
	target := strings.TrimRight(s.opts.EditorBaseURL, "/") + "/?" + q.Encode()
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	perms := make([]string, 0, len(auth.OwnerPermissions()))
	for _, p := range auth.OwnerPermissions() {
		perms = append(perms, string(p))
	}

	caps := map[string]any{
		"thumbnails":        "server",
		"editThumbnails":    "server",
		"auxiliaryChannels": true,
		"photoArtifacts":    s.photoArtifactsCaps(),
		"ratings":           true,
		"colorLabels":       true,
		"keywords":          true,
		"variants":          true,
		"ops":               true,
		"changes":           true,
		"changeFeed":        true,
		"rangeQueries":      true,
		"writeBack":         true,
		"originals":         "ranged",
		"handoff":           true,
		"acceptsRenders":    true,
		"presets":           true,
		"ingest":            s.ingestCaps(),
		"serverExport":      s.serverExportCaps(),
		"inference":         s.inferenceCaps(),
		"combine":           s.combineCaps(),
		"blobs":             []string{"t0", "t1", "t2", "original"},
		"facets":            true,
		"exifIndex":         true,
		"sorts":             []string{"captured", "imported", "edited", "name", "rating", "camera", "lens", "focalLength", "aperture", "iso", "shutterSpeed"},
		"search":            []string{"q", "rating", "flag", "label", "keyword", "kind", "folder", "camera", "lens", "focalLength", "focalMin", "focalMax", "fNumber", "aperture", "apertureMin", "apertureMax", "iso", "isoMin", "isoMax", "shutterSpeed", "shutterMin", "shutterMax", "capturedAfter", "capturedBefore"},
	}
	if up := s.getUpdateStatus(); up != nil {
		caps["autoUpdate"] = up
	}
	s.extraCaps(caps)

	lib := map[string]any{
		"id":   s.opts.LibraryID,
		"name": s.opts.LibraryName,
	}
	if s.opts.ScratchName != "" {
		lib["scratch"] = s.opts.ScratchName
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version": 1,
		"protocol": map[string]any{
			"name":      "hdrtoys-lp",
			"version":   2,
			"minCompat": 1,
		},
		"profiles":    []string{remoteLibraryProfile},
		"caps":        caps,
		"permissions": perms,
		"auth":        s.gate.Describe(),
		"limits": map[string]any{
			"maxOpsBatch":              maxOpsBatch,
			"maxOpsBodyBytes":          maxOpsBodyBytes,
			"maxRangeLimit":            maxRangeLimit,
			"maxCursorLimit":           maxCursorLimit,
			"maxEditThumbnailBytes":    maxEditThumbnailBytes,
			"maxAuxChannelBytes":       MaxAuxChannelBytes,
			"maxArtifactBytes":         MaxDenoisedArtifactBytes,
			"maxDenoisedArtifactBytes": MaxDenoisedArtifactBytes,
			"maxMaskArtifactBytes":     MaxMaskArtifactBytes,
			"maxCubeBlobBytes":         MaxCubeBlobBytes,
			"maxRenderBytes":           maxRenderBytes,
			"maxImportBatch":           maxImportBatch,
			"maxExportBatch":           maxExportBatch,
			"maxInferenceBatch":        maxInferenceBatch,
		},
		"library": lib,
	})
}

// handleAuthSession serializes the session wrapRoute obtained from
// Gate.Exchange.
func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := r.Context().Value(sessionKey{}).(auth.Session)
	if !ok {
		writeError(w, http.StatusInternalServerError, "session exchange ran outside the gate")
		return
	}
	perms := make([]string, 0, len(sess.Principal.Scopes))
	for _, perm := range auth.OwnerPermissions() {
		if sess.Principal.Scopes[perm] {
			perms = append(perms, string(perm))
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	body := map[string]any{
		"token":       sess.Token,
		"subject":     sess.Principal.Subject,
		"expiresAt":   sess.ExpiresAt.Format(time.RFC3339),
		"permissions": perms,
	}
	if sess.RefreshToken != "" {
		body["refreshToken"] = sess.RefreshToken
		body["refreshExpiresAt"] = sess.RefreshExpiresAt.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, body)
}

func firstQueryValue(q url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

func parsePositiveFloatParam(q url.Values, keys ...string) *float64 {
	raw := firstQueryValue(q, keys...)
	if raw == "" {
		return nil
	}
	if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
		return &v
	}
	return nil
}

func parsePositiveIntParam(q url.Values, keys ...string) *int {
	raw := firstQueryValue(q, keys...)
	if raw == "" {
		return nil
	}
	if v, err := strconv.Atoi(raw); err == nil && v > 0 {
		return &v
	}
	return nil
}

func parseShutterParam(q url.Values, keys ...string) *float64 {
	raw := firstQueryValue(q, keys...)
	if raw == "" {
		return nil
	}
	if sec, ok := index.ParseShutterSeconds(raw); ok {
		return &sec
	}
	return nil
}

func parseFilter(r *http.Request) index.Filter {
	q := r.URL.Query()
	f := index.Filter{
		Query:          q.Get("q"),
		Flag:           q.Get("flag"),
		Label:          q.Get("label"),
		Keywords:       q["keyword"],
		Kind:           strings.Join(q["kind"], ","),
		Folder:         q.Get("folder"),
		Camera:         firstQueryValue(q, "camera"),
		Lens:           firstQueryValue(q, "lens"),
		FocalLength:    parsePositiveFloatParam(q, "focalLength"),
		FocalMin:       parsePositiveFloatParam(q, "focalLengthMin", "focalMin"),
		FocalMax:       parsePositiveFloatParam(q, "focalLengthMax", "focalMax"),
		FNumber:        parsePositiveFloatParam(q, "fNumber", "aperture"),
		FNumberMin:     parsePositiveFloatParam(q, "fNumberMin", "apertureMin"),
		FNumberMax:     parsePositiveFloatParam(q, "fNumberMax", "apertureMax"),
		ISO:            parsePositiveIntParam(q, "iso"),
		ISOMin:         parsePositiveIntParam(q, "isoMin"),
		ISOMax:         parsePositiveIntParam(q, "isoMax"),
		ShutterSpeed:   firstQueryValue(q, "shutterSpeed", "shutter"),
		ShutterMin:     parseShutterParam(q, "shutterMin", "shutterSpeedMin"),
		ShutterMax:     parseShutterParam(q, "shutterMax", "shutterSpeedMax"),
		CapturedAfter:  firstQueryValue(q, "capturedAfter"),
		CapturedBefore: firstQueryValue(q, "capturedBefore"),
		Sort:           q.Get("sort"),
		Dir:            q.Get("dir"),
	}
	if v := strings.TrimSpace(q.Get("rating")); v != "" {
		if strings.EqualFold(v, "unrated") {
			f.RatingUnrated = true
		} else if n, err := strconv.Atoi(v); err == nil {
			f.Rating = &n
		}
	}
	if v := q.Get("rating_gte"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.RatingGte = &n
		}
	}
	return f
}

func (s *Server) populateAssetURLs(r *http.Request, a *index.Asset, includeFullEXIF bool) {
	origin := s.selfOrigin(r)
	esc := url.PathEscape(a.ID)
	// The version makes the URL name exactly the bytes it returns, so a
	// browser never shows a cached thumbnail after the photo or its edited
	// preview was replaced.
	a.ThumbnailURL = origin + "/assets/" + esc + "/file?tier=thumb&v=" + url.QueryEscape(a.ThumbnailVersion)
	a.RawURL = origin + "/assets/" + esc + "/file?tier=original"
	a.RecipeURL = origin + "/assets/" + esc + "/recipe"
	if !includeFullEXIF {
		a.EXIF = nil
	}
}

func (s *Server) handleAssetsCount(w http.ResponseWriter, r *http.Request) {
	cnt, err := s.idx.Count(r.Context(), parseFilter(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total": cnt,
		"count": cnt,
		"exact": true,
	})
}

func (s *Server) handleAssetsFacets(w http.ResponseWriter, r *http.Request) {
	facets, err := s.idx.Facets(r.Context(), parseFilter(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, facets)
}

func (s *Server) handleAssetsRange(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	if limit > maxRangeLimit {
		limit = maxRangeLimit
	}
	fields := strings.ToLower(strings.TrimSpace(q.Get("fields")))

	f := parseFilter(r)
	if fields == "grid" {
		f.OmitFullEXIF = true
	}
	items, total, err := s.idx.Range(r.Context(), f, offset, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if fields == "grid" {
		grid := make([]index.GridAsset, len(items))
		for i := range items {
			s.populateAssetURLs(r, &items[i], false)
			grid[i] = items[i].ToGrid()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"offset": offset,
			"limit":  limit,
			"total":  total,
			"exact":  true,
			"assets": grid,
		})
		return
	}

	for i := range items {
		s.populateAssetURLs(r, &items[i], true)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"offset": offset,
		"limit":  limit,
		"total":  total,
		"exact":  true,
		"assets": items,
	})
}

func (s *Server) handleAssetsList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cursor := q.Get("cursor")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	if limit > maxCursorLimit {
		limit = maxCursorLimit
	}
	fields := strings.ToLower(strings.TrimSpace(q.Get("fields")))

	f := parseFilter(r)
	f.OmitFullEXIF = true
	items, nextCursor, total, err := s.idx.ListCursor(r.Context(), f, cursor, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if fields == "grid" {
		grid := make([]index.GridAsset, len(items))
		for i := range items {
			s.populateAssetURLs(r, &items[i], false)
			grid[i] = items[i].ToGrid()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"assets":     grid,
			"nextCursor": nextCursor,
			"total":      total,
		})
		return
	}
	for i := range items {
		// Thin list projection (omit heavy full EXIF; GET /assets/{id} serves full EXIF).
		s.populateAssetURLs(r, &items[i], false)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assets":     items,
		"nextCursor": nextCursor,
		"total":      total,
	})
}

func (s *Server) handleAssetGet(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.populateAssetURLs(r, asset, true)
	writeJSON(w, http.StatusOK, asset)
}

func (s *Server) handleAssetBlob(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Every tier reads the source photo: confirm it is still the regular
	// file inside its folder that was indexed, not a link swapped in since.
	src, info, err := openSource(asset)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if err != nil {
		writeError(w, http.StatusNotFound, "source file is not a regular file inside its library folder")
		return
	}
	tier := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tier")))
	if tier == "" || tier == "original" {
		s.serveOriginal(w, r, asset, src, info)
		return
	}
	liveRev, revErr := index.SourceRevisionOf(src, info)
	if revErr != nil {
		liveRev = asset.SourceRevision
	}
	_ = src.Close()

	editThumbPath, _ := sidecar.EditThumbnailPath(asset.SidecarRoot, asset.RelPath)
	if editThumbPath != "" && !s.idx.Sidecars().IsEditThumbnailFreshWithOptions(asset.SidecarRoot, asset.RelPath, liveSourceReadOptions(asset, liveRev, info)) {
		editThumbPath = ""
	}
	res, err := s.thumbs.Resolve(r.Context(), asset.AbsPath, liveRev, editThumbPath, tier)
	if errors.Is(err, thumb.ErrOverloaded) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "thumbnail worker pool saturated")
		return
	}
	if err != nil {
		// Fall back cleanly to original stream if thumbnail extraction is unsupported for an exotic format.
		if tier == "t2" || tier == "preview" {
			if src, info, err := openSource(asset); err == nil {
				s.serveOriginal(w, r, asset, src, info)
				return
			}
		}
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	w.Header().Set("ETag", res.ETag)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	w.Header().Set("X-HDRT-Tier-Source", res.TierSource)
	w.Header().Set("Cache-Control", "private, max-age=3600, stale-while-revalidate=86400")

	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), res.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", res.MIME)
	w.Header().Set("Content-Length", strconv.Itoa(len(res.Data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Data)
}

// openSource opens an asset's photo strictly inside its library folder.
func openSource(asset *index.Asset) (*os.File, os.FileInfo, error) {
	if asset.FolderRoot == "" {
		return nil, nil, os.ErrNotExist
	}
	return safefile.OpenRegularInRoot(asset.FolderRoot, filepath.FromSlash(asset.RelPath))
}

// serveOriginal streams src (opened by openSource) and closes it.
func (s *Server) serveOriginal(w http.ResponseWriter, r *http.Request, asset *index.Asset, src *os.File, info os.FileInfo) {
	defer func() { _ = src.Close() }()
	select {
	case s.streamSem <- struct{}{}:
		defer func() { <-s.streamSem }()
	case <-r.Context().Done():
		return
	case <-time.After(1500 * time.Millisecond):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "stream capacity saturated")
		return
	}

	s.activeStreams.Add(1)
	defer s.activeStreams.Add(-1)

	etag := fmt.Sprintf(`"%s"`, asset.SourceRevision)
	w.Header().Set("Content-Type", asset.MIME)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Encoding", "identity")
	w.Header().Set("Accept-Ranges", "bytes")
	// ServeContent leaves Content-Length off a full response whenever
	// Content-Encoding is set, and clients then see a chunked body of unknown
	// size (no download progress). Range, conditional and error replies
	// overwrite or drop this themselves.
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("ETag", etag)
	w.Header().Set("X-HDRT-Source-Revision", asset.SourceRevision)
	w.Header().Set("X-HDRT-Tier-Source", "original")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename=%q`, asset.Name))

	rs := s.wrapStream(r.Context(), src)
	http.ServeContent(w, r, asset.Name, info.ModTime().UTC(), rs)
}

func (s *Server) handleAssetRecipe(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := s.idx.Sidecars().Read(asset.FolderRoot, asset.SidecarRoot, asset.RelPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if res.Sidecar == nil || res.Sidecar.Recipe == nil || res.Sidecar.Recipe.V == nil {
		writeError(w, http.StatusNotFound, "recipe not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assetId": asset.ID,
		"recipe":  res.Sidecar.Recipe.V,
		"hlc":     res.Sidecar.Recipe.HLC,
	})
}

// legacyRatingDevice is the op device of writes made through the non-HLC
// POST /assets/{id}/rating endpoint.
const legacyRatingDevice = "cloudedits-v1"

func (s *Server) handlePostRating(w http.ResponseWriter, r *http.Request) {
	assetID := r.PathValue("id")
	var req struct {
		Rating *int `json:"rating"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSmallJSONBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Rating == nil {
		writeError(w, http.StatusBadRequest, "invalid rating payload")
		return
	}
	rating := *req.Rating
	if rating < 0 || rating > 5 {
		writeError(w, http.StatusBadRequest, "rating must be between 0 and 5")
		return
	}
	// Legacy v1 non-HLC rating write: use the monotonic v1 clock when no modern
	// HLC has touched this asset's rating yet so real HLC sync clients with
	// slight clock skew remain authoritative; otherwise advance the server clock.
	//
	// The v1 clock's wall time is pinned, so only its counter orders v1 writes,
	// and that counter restarts at zero with the process. It is therefore
	// advanced past the last v1 op this library journaled and past the cell
	// already on disk before it ticks; otherwise a write after a restart reuses
	// a journaled (device, hlc) and is discarded as a duplicate, or loses
	// last-writer-wins to the older cell.
	s.v1Seed.Do(func() {
		if last, lerr := s.idx.LastOpHLC(r.Context(), legacyRatingDevice); lerr == nil && last != "" {
			_ = s.v1Clock.Observe(last)
		}
	})
	useServerClock := false
	if asset, aerr := s.idx.GetAsset(r.Context(), assetID); aerr == nil {
		if res, rerr := s.idx.Sidecars().Read(asset.FolderRoot, asset.SidecarRoot, asset.RelPath); rerr == nil && res.Sidecar != nil {
			if cell, ok := res.Sidecar.Fields["rating"]; ok {
				if strings.HasSuffix(cell.HLC, "-v1") {
					_ = s.v1Clock.Observe(cell.HLC)
				} else {
					_ = s.clock.Observe(cell.HLC)
					useServerClock = true
				}
			}
		}
	}
	var writeHLC string
	if useServerClock {
		writeHLC = s.clock.Tick()
	} else {
		writeHLC = s.v1Clock.Tick()
	}
	op := sidecar.TruthOp{
		HLC:      writeHLC,
		Device:   legacyRatingDevice,
		AssetKey: assetID,
		Field:    "rating",
		Value:    rating,
	}
	receipts, err := s.idx.ApplyOpsBatch(r.Context(), []sidecar.TruthOp{op})
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeApplyFailure(w, err)
		return
	}
	if status, message, rejected := singleOpRejection(receipts); rejected {
		writeError(w, status, message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"assetId":  assetID,
		"rating":   rating,
		"durable":  true,
		"receipts": receipts,
	})
}

func (s *Server) handleAssetVariants(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := s.idx.Sidecars().Read(asset.FolderRoot, asset.SidecarRoot, asset.RelPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	incTomb := strings.EqualFold(r.URL.Query().Get("includeTombstones"), "true") || r.URL.Query().Get("includeTombstones") == "1"
	origin := s.selfOrigin(r)
	escAsset := url.PathEscape(asset.ID)

	variants := []map[string]any{}
	if res.Sidecar != nil {
		for _, vr := range res.Sidecar.Variants {
			if vr.Tombstone && !incTomb {
				continue
			}
			name := vr.ID
			if vr.Name != nil && strings.TrimSpace(*vr.Name) != "" {
				name = *vr.Name
			}
			m := map[string]any{
				"id":        vr.ID,
				"name":      name,
				"hlc":       vr.HLC,
				"recipeUrl": origin + "/assets/" + escAsset + "/variants/" + url.PathEscape(vr.ID) + "/recipe",
			}
			if vr.Recipe != nil {
				m["recipe"] = vr.Recipe
			}
			if vr.Tombstone {
				m["tombstone"] = true
			}
			for k, v := range vr.Extra {
				m[k] = v
			}
			variants = append(variants, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assetId":  asset.ID,
		"variants": variants,
	})
}

func (s *Server) handleVariantRecipe(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	variantID := strings.TrimSpace(r.PathValue("variantId"))
	res, err := s.idx.Sidecars().Read(asset.FolderRoot, asset.SidecarRoot, asset.RelPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if res.Sidecar != nil {
		for _, vr := range res.Sidecar.Variants {
			if vr.ID == variantID && !vr.Tombstone && vr.Recipe != nil {
				writeJSON(w, http.StatusOK, vr.Recipe)
				return
			}
		}
	}
	writeError(w, http.StatusNotFound, "variant recipe not found")
}

func (s *Server) handleDeleteVariant(w http.ResponseWriter, r *http.Request) {
	assetID := r.PathValue("id")
	variantID := strings.TrimSpace(r.PathValue("variantId"))
	if variantID == "" {
		writeError(w, http.StatusBadRequest, "missing variantId")
		return
	}
	op := sidecar.TruthOp{
		HLC:      s.clock.Tick(),
		Device:   "cloudedits",
		AssetKey: assetID,
		Field:    "variant",
		Value: map[string]any{
			"id":        variantID,
			"tombstone": true,
		},
	}
	receipts, err := s.idx.ApplyOpsBatch(r.Context(), []sidecar.TruthOp{op})
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeApplyFailure(w, err)
		return
	}
	if status, message, rejected := singleOpRejection(receipts); rejected {
		writeError(w, status, message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"durable":  true,
		"receipts": receipts,
	})
}

// writeApplyFailure answers a failed op application. A sidecar another
// process kept rewriting is a passing condition, so it is 503 with Retry-After
// (the client keeps the ops and sends them again); anything else is the
// request's own fault.
func writeApplyFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, sidecar.ErrContended) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// singleOpRejection maps the receipt of a one-op endpoint onto an HTTP error:
// those endpoints address exactly one asset, so a rejected op is the request's
// own failure rather than one receipt among many.
func singleOpRejection(receipts []index.OpReceipt) (status int, message string, rejected bool) {
	if len(receipts) != 1 || receipts[0].Status != "rejected" {
		return 0, "", false
	}
	if receipts[0].Reason == index.ReasonAssetNotFound {
		return http.StatusNotFound, "asset not found", true
	}
	return http.StatusBadRequest, "invalid operation", true
}

func (s *Server) handlePostOps(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOpsBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("ops body exceeds %d bytes", maxOpsBodyBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "failed to read ops body")
		return
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		writeError(w, http.StatusBadRequest, "empty ops body")
		return
	}

	var ops []sidecar.TruthOp
	switch trimmed[0] {
	case '[':
		decoded, err := sidecar.DecodeOps([]byte(trimmed))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid ops array JSON: "+err.Error())
			return
		}
		ops = decoded
	case '{':
		var env map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			writeError(w, http.StatusBadRequest, "invalid ops envelope JSON: "+err.Error())
			return
		}
		rawOps, ok := env["ops"]
		if !ok {
			writeError(w, http.StatusBadRequest, "ops body must be a JSON array or {\"ops\": [...]}")
			return
		}
		decoded, err := sidecar.DecodeOps(rawOps)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid ops array: "+err.Error())
			return
		}
		ops = decoded
	default:
		writeError(w, http.StatusBadRequest, "ops body must be a JSON array or {\"ops\": [...]}")
		return
	}

	if len(ops) > maxOpsBatch {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("batch exceeds max %d ops", maxOpsBatch))
		return
	}
	for _, op := range ops {
		_ = s.clock.Observe(op.HLC)
	}

	receipts, err := s.idx.ApplyOpsBatch(r.Context(), ops)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeApplyFailure(w, err)
		return
	}

	applied, duplicates, stale, rejected := 0, 0, 0, 0
	for _, rc := range receipts {
		switch rc.Status {
		case "applied":
			applied++
		case "duplicate":
			duplicates++
		case "stale":
			stale++
		case "rejected":
			rejected++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"durable":    true,
		"applied":    applied,
		"duplicates": duplicates,
		"stale":      stale,
		"rejected":   rejected,
		"receipts":   receipts,
	})
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	since := r.URL.Query().Get("since")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	feed, err := s.idx.ChangesSince(r.Context(), since, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range feed.Assets {
		s.populateAssetURLs(r, &feed.Assets[i], false)
	}
	writeJSON(w, http.StatusOK, feed)
}

func (s *Server) handlePutEditThumbnail(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	liveRev, liveHash, srcInfo, err := liveSourceRevisionAndHash(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeSourceRevisionConflict(w, liveRev, "source photo has a different revision than requested")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxEditThumbnailBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "edit thumbnail exceeds 4 MiB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "read body failed")
		return
	}
	if !formats.IsJPEGMagic(data) {
		writeError(w, http.StatusUnsupportedMediaType, "edit thumbnail must be a valid JPEG (FF D8 FF)")
		return
	}

	writeOpts := sidecar.PhotoArtifactWriteOptions{
		SourceRevision:    liveRev,
		SourceContentHash: liveHash,
		IfMatch:           r.Header.Get("If-Match"),
		FolderRoot:        asset.FolderRoot,
		ReadOptions: sidecar.PhotoArtifactReadOptions{
			SourceRevision:    liveRev,
			SourceModTime:     srcInfo.ModTime(),
			SourceContentHash: func() (string, error) { return liveHash, nil },
		},
		Precommit: func() error {
			curRev, _, rErr := liveSourceRevision(asset)
			if rErr != nil {
				return rErr
			}
			if curRev != liveRev {
				return &sourceRevisionConflictError{CurrentRevision: curRev}
			}
			return nil
		},
	}
	if _, err := s.idx.Sidecars().WriteEditThumbnailWithOptions(asset.SidecarRoot, asset.RelPath, data, writeOpts); err != nil {
		var (
			preErr  *sidecar.PreconditionFailedError
			revConf *sourceRevisionConflictError
		)
		switch {
		case errors.As(err, &preErr):
			writePreconditionFailed(w, liveRev, preErr.CurrentETag, "edit thumbnail changed since it was read")
		case errors.As(err, &revConf):
			writeSourceRevisionConflict(w, revConf.CurrentRevision, "source photo changed while edit thumbnail was uploading")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// The preview is stored; a journal that cannot be appended only delays
	// other clients until the next folder scan notices the new file.
	_ = s.idx.NoteEditThumbnail(r.Context(), asset)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"assetId":        asset.ID,
		"tierSource":     "edit-thumbnail",
		"sizeBytes":      len(data),
		"sourceRevision": liveRev,
	})
}

func auxChannelETag(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf(`"sha256-%x"`, sum[:16])
}

// ifNoneMatchMatches reports whether an If-None-Match header names etag. The
// header may list several tags or be "*", and it is evaluated with the weak
// comparison (RFC 9110 13.1.2), so W/"x" matches "x".
func ifNoneMatchMatches(header, etag string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimSpace(part)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == want {
			return true
		}
	}
	return false
}

func (s *Server) handleGetAuxChannel(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channel")
	if _, err := sidecar.ValidateAuxChannel(channel); err != nil {
		writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, srcInfo, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeSourceRevisionConflict(w, liveRev, "source photo has a different revision than requested")
		return
	}

	data, _, err := s.idx.Sidecars().ReadAuxChannelWithOptions(asset.FolderRoot, asset.SidecarRoot, asset.RelPath, channel, liveSourceReadOptions(asset, liveRev, srcInfo))
	if errors.Is(err, sidecar.ErrInvalidAuxChannel) {
		writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "auxiliary channel not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	contentType, ok := formats.AuxChannelContentType(data)
	if !ok {
		writeError(w, http.StatusInternalServerError, "unrecognized auxiliary channel media type")
		return
	}

	etag := auxChannelETag(data)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-HDRT-Aux-Channel", channel)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handlePutAuxChannel(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channel")
	if _, err := sidecar.ValidateAuxChannel(channel); err != nil {
		writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, liveHash, srcInfo, err := liveSourceRevisionAndHash(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeSourceRevisionConflict(w, liveRev, "source photo has a different revision than requested")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxAuxChannelBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("auxiliary channel exceeds %d bytes", MaxAuxChannelBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "read body failed")
		return
	}
	_, contentType, ok := formats.AuxChannelSuffixForData(channel, data)
	if !ok {
		writeError(w, http.StatusUnsupportedMediaType, "auxiliary channel must be a valid JPEG or PNG")
		return
	}

	writeOpts := sidecar.PhotoArtifactWriteOptions{
		SourceRevision:    liveRev,
		SourceContentHash: liveHash,
		IfMatch:           r.Header.Get("If-Match"),
		FolderRoot:        asset.FolderRoot,
		ReadOptions: sidecar.PhotoArtifactReadOptions{
			SourceRevision:    liveRev,
			SourceModTime:     srcInfo.ModTime(),
			SourceContentHash: func() (string, error) { return liveHash, nil },
		},
		Precommit: func() error {
			curRev, _, rErr := liveSourceRevision(asset)
			if rErr != nil {
				return rErr
			}
			if curRev != liveRev {
				return &sourceRevisionConflictError{CurrentRevision: curRev}
			}
			return nil
		},
	}
	if _, err := s.idx.Sidecars().WriteAuxChannelWithOptions(asset.SidecarRoot, asset.RelPath, channel, data, writeOpts); err != nil {
		var (
			preErr  *sidecar.PreconditionFailedError
			revConf *sourceRevisionConflictError
		)
		switch {
		case errors.Is(err, sidecar.ErrInvalidAuxChannel):
			writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		case errors.Is(err, sidecar.ErrUnsupportedAuxFormat):
			writeError(w, http.StatusUnsupportedMediaType, "auxiliary channel must be a valid JPEG or PNG")
		case errors.As(err, &preErr):
			writePreconditionFailed(w, liveRev, preErr.CurrentETag, "auxiliary channel changed since it was read")
		case errors.As(err, &revConf):
			writeSourceRevisionConflict(w, revConf.CurrentRevision, "source photo changed while auxiliary channel was uploading")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	etag := auxChannelETag(data)
	w.Header().Set("ETag", etag)
	w.Header().Set("X-HDRT-Aux-Channel", channel)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"assetId":        asset.ID,
		"channel":        channel,
		"bytes":          len(data),
		"contentType":    contentType,
		"etag":           etag,
		"sourceRevision": liveRev,
	})
}

func (s *Server) handleDeleteAuxChannel(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channel")
	if _, err := sidecar.ValidateAuxChannel(channel); err != nil {
		writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	deleted, err := s.idx.Sidecars().DeleteAuxChannel(asset.SidecarRoot, asset.RelPath, channel)
	if errors.Is(err, sidecar.ErrInvalidAuxChannel) {
		writeError(w, http.StatusBadRequest, "invalid auxiliary channel")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"assetId": asset.ID,
		"channel": channel,
		"deleted": deleted,
	})
}

func (s *Server) handlePostRender(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	renderID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if renderID == "" {
		renderID = strings.TrimSpace(r.URL.Query().Get("renderId"))
	}
	variantID := strings.TrimSpace(r.URL.Query().Get("variantId"))
	if variantID == "" {
		variantID = strings.TrimSpace(r.Header.Get("X-HDRToys-Variant-Id"))
	}
	mimeType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRenderBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "render exceeds 64 MiB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "read render failed")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty render payload")
		return
	}

	entry, created, err := s.idx.Sidecars().SaveRender(asset.SidecarRoot, asset.RelPath, renderID, variantID, mimeType, data)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"created": created,
		"render":  entry,
	})
}

func (s *Server) handleListRenders(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries, err := s.idx.Sidecars().ListRenders(asset.SidecarRoot, asset.RelPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assetId": asset.ID,
		"renders": entries,
	})
}

func (s *Server) handleCreateHandoff(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxHandoffBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid handoff body")
		return
	}
	if !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "handoff body must be valid JSON")
		return
	}
	entry := s.handoffs.Create(body)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":        entry.ID,
		"url":       s.selfOrigin(r) + "/h/" + entry.ID,
		"expiresAt": entry.ExpiresAt.Format(time.RFC3339),
	})
}

func (s *Server) handleGetHandoff(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	entry, ok := s.handoffs.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "handoff not found or expired")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.Payload)
}

type ctxReadSeeker struct {
	ctx context.Context
	rs  io.ReadSeeker
}

func (c *ctxReadSeeker) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.rs.Read(p)
}

func (c *ctxReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.rs.Seek(offset, whence)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	code := "internal-error"
	switch status {
	case http.StatusBadRequest:
		code = "bad-request"
	case http.StatusUnauthorized:
		code = "unauthorized"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusNotFound:
		code = "not-found"
	case http.StatusRequestEntityTooLarge:
		code = "payload-too-large"
	case http.StatusUnsupportedMediaType:
		code = "unsupported-media-type"
	case http.StatusUnprocessableEntity:
		code = "unprocessable-entity"
	case http.StatusTooManyRequests:
		code = "rate-limited"
	case http.StatusNotImplemented:
		code = "unsupported-capability"
	case http.StatusServiceUnavailable:
		code = "service-unavailable"
	}
	writeAPIError(w, status, code, msg)
}
