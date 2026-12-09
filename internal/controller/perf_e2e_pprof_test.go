package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"

	. "github.com/onsi/ginkgo/v2"
)

// perfProfStart starts profiling one phase when PROMOTER_PERF_PPROF_DIR is set. The returned function
// stops it and writes, into that directory:
//   - cpu-k<K>-<phase>.pb.gz: CPU of the test process (controllers and test driver) during the phase;
//   - allocs-k<K>-<phase>-{start,end}.pb.gz: cumulative allocations at the phase's start and end, for
//     go tool pprof -diff_base start end;
//   - heap-k<K>-<phase>.pb.gz: live heap at the end of the phase, after a GC.
//
// Git runs in child processes and does not appear here.
func perfProfStart(k int, phase string) func() {
	dir := os.Getenv("PROMOTER_PERF_PPROF_DIR")
	if dir == "" {
		return func() {}
	}
	GinkgoHelper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		Fail(err.Error())
	}
	name := func(kind, suffix string) string {
		return filepath.Join(dir, fmt.Sprintf("%s-k%d-%s%s.pb.gz", kind, k, phase, suffix))
	}
	write := func(profile, path string) {
		f, err := os.Create(path)
		if err != nil {
			Fail(err.Error())
		}
		defer f.Close()
		if err := pprof.Lookup(profile).WriteTo(f, 0); err != nil {
			Fail(err.Error())
		}
	}
	write("allocs", name("allocs", "-start"))
	cpu, err := os.Create(name("cpu", ""))
	if err != nil {
		Fail(err.Error())
	}
	if err := pprof.StartCPUProfile(cpu); err != nil {
		Fail(err.Error())
	}
	return func() {
		pprof.StopCPUProfile()
		_ = cpu.Close()
		write("allocs", name("allocs", "-end"))
		runtime.GC()
		write("heap", name("heap", ""))
	}
}
