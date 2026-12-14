//go:build race

package api

// sloEnforceLatency is false under -race because Go's race detector instruments
// every pure-Go SQLite VM and scrypt memory access (20-50x CPU overhead).
// Under -race, TestEveryEndpointSLODocumentedAndWithinBudget still enforces
// 100% docs/SLOS.md <-> RouteSpec parity, first-principles bounds, happy-path
// HTTP status codes, and race-freedom across every route.
const sloEnforceLatency = false
