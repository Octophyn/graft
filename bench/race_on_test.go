//go:build race

package bench

// The race detector instruments allocations, so absolute allocation budgets
// are only checked in normal builds (make ci runs both).
const raceEnabled = true
