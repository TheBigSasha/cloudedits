//go:build !race

package api

// sloEnforceLatency is true in standard (non-race) builds so every route is
// held strictly to its exact ratcheted RouteSpec.SLOBudgetMs.
const sloEnforceLatency = true
