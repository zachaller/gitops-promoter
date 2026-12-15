//go:build rrcperf

package git

// ResetProcessCachesForPerf clears the process-wide caches that RestoreBlockState consults
// (detectRollback results and RestoreStateCommit answers), so a benchmark can measure a cold
// ReleaseRestoredCommit reconcile, one whose tip no ChangeTransferPolicy in this process has seen.
// Test-only, perf harness only.
func ResetProcessCachesForPerf() {
	rollbackCacheMu.Lock()
	clear(rollbackCache)
	rollbackCacheMu.Unlock()

	pathCommits.mu.Lock()
	clear(pathCommits.results)
	pathCommits.mu.Unlock()

	backfilledTipsMu.Lock()
	clear(backfilledTips)
	backfilledTipsMu.Unlock()
}

// SetGitBinForPerf points the package at another git executable (a counting wrapper) and returns
// the previous one. Test-only, perf harness only; not safe while git commands are running.
func SetGitBinForPerf(path string) string {
	prev := gitBin
	gitBin = path
	return prev
}
