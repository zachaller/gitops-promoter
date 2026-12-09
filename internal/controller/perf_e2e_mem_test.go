package controller

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"
)

// perfMem samples, every perfMemInterval, the memory of the controllers' git subprocesses (the
// summed PSS of every git process descended from this test process) and the Go heap and RSS of this
// process, which runs the controllers. Peaks and means are kept since the last perfMemReset.
// Sampling misses git processes shorter than the interval, so the git numbers are a lower bound.
const perfMemInterval = 100 * time.Millisecond

type perfMemStats struct {
	gitPSSPeak, gitPSSSum, gitProcsPeak, heapPeak, rssPeak float64
	samples                                                float64
}

var (
	perfMemOnce sync.Once
	perfMemMu   sync.Mutex
	perfMemCur  perfMemStats
)

func perfMemReset() {
	perfMemOnce.Do(func() { go perfMemLoop() })
	perfMemMu.Lock()
	perfMemCur = perfMemStats{}
	perfMemMu.Unlock()
}

func perfMemRead() perfExtra {
	perfMemMu.Lock()
	s := perfMemCur
	perfMemMu.Unlock()
	mean := 0.0
	if s.samples > 0 {
		mean = s.gitPSSSum / s.samples
	}
	return perfExtra{
		"git_pss_peak_mb":   s.gitPSSPeak / 1024,
		"git_pss_mean_mb":   mean / 1024,
		"git_procs_peak":    s.gitProcsPeak,
		"ctrl_heap_peak_mb": s.heapPeak / (1 << 20),
		"ctrl_rss_peak_mb":  s.rssPeak / 1024,
		"mem_samples":       s.samples,
	}
}

func perfMemLoop() {
	self := os.Getpid()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	for {
		time.Sleep(perfMemInterval)
		pss, procs := perfGitMemory(self)
		metrics.Read(sample)
		heap := float64(sample[0].Value.Uint64())
		rss := perfStatusKB(filepath.Join("/proc", strconv.Itoa(self), "status"), "VmRSS:")
		perfMemMu.Lock()
		s := &perfMemCur
		s.samples++
		s.gitPSSSum += pss
		s.gitPSSPeak = max(s.gitPSSPeak, pss)
		s.gitProcsPeak = max(s.gitProcsPeak, procs)
		s.heapPeak = max(s.heapPeak, heap)
		s.rssPeak = max(s.rssPeak, rss)
		perfMemMu.Unlock()
	}
}

// perfGitMemory returns the summed PSS in kB of the git processes descended from root, and how many there are.
func perfGitMemory(root int) (float64, float64) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, 0
	}
	parent := map[int]int{}
	comm := map[int]string{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may contain spaces, so split after the last ')'.
		s := string(b)
		open, closing := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if open < 0 || closing < open {
			continue
		}
		fields := strings.Fields(s[closing+1:])
		if len(fields) < 2 {
			continue
		}
		ppid, _ := strconv.Atoi(fields[1])
		parent[pid] = ppid
		comm[pid] = s[open+1 : closing]
	}
	var pss, n float64
	for pid, c := range comm {
		if !strings.HasPrefix(c, "git") {
			continue
		}
		descends := false
		for p, hops := parent[pid], 0; p > 1 && hops < 64; p, hops = parent[p], hops+1 {
			if p == root {
				descends = true
				break
			}
		}
		if !descends {
			continue
		}
		dir := filepath.Join("/proc", strconv.Itoa(pid))
		v := perfStatusKB(filepath.Join(dir, "smaps_rollup"), "Pss:")
		if v == 0 {
			v = perfStatusKB(filepath.Join(dir, "status"), "VmRSS:")
		}
		pss += v
		n++
	}
	return pss, n
}

// perfStatusKB returns the kB value of the first line starting with key in a /proc file.
func perfStatusKB(path, key string) float64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, key) {
			fields := strings.Fields(line[len(key):])
			if len(fields) > 0 {
				v, _ := strconv.ParseFloat(fields[0], 64)
				return v
			}
		}
	}
	return 0
}

// perfScmBytes reads the log hack/bench/gitcount writes beside scmserver's git (PROMOTER_PERF_SCM_BYTES_LOG)
// and returns running totals for the repository whose URL path contains repoPath, leaving out the fixture's
// own requests. The log only grows, so it is read from where the last call stopped.
var (
	perfBytesMu     sync.Mutex
	perfBytesOffset int64
	perfBytesTotals = map[string]map[string]float64{}
	perfBytesRest   string
)

func perfScmBytes(repoPath string) map[string]float64 {
	out := map[string]float64{}
	path := os.Getenv("PROMOTER_PERF_SCM_BYTES_LOG")
	if path == "" {
		return out
	}
	perfBytesMu.Lock()
	defer perfBytesMu.Unlock()
	if f, err := os.Open(path); err == nil {
		if _, err := f.Seek(perfBytesOffset, 0); err == nil {
			b, _ := io.ReadAll(f)
			perfBytesOffset += int64(len(b))
			data := perfBytesRest + string(b)
			lines := strings.Split(data, "\n")
			perfBytesRest = lines[len(lines)-1]
			for _, line := range lines[:len(lines)-1] {
				parts := strings.Split(line, "\t")
				if len(parts) != 4 || parts[1] == "1" {
					continue
				}
				in, _ := strconv.ParseFloat(parts[2], 64)
				outB, _ := strconv.ParseFloat(parts[3], 64)
				// PATH_INFO is /<repo dir>/<suffix>; key the totals by the full path minus the suffix.
				p := parts[0]
				var kind string
				switch {
				case strings.HasSuffix(p, "/git-upload-pack"):
					kind = "upload_pack"
				case strings.HasSuffix(p, "/info/refs"):
					kind = "info_refs"
				case strings.HasSuffix(p, "/git-receive-pack"):
					kind = "receive_pack"
				default:
					kind = "other"
				}
				t := perfBytesTotals[p]
				if t == nil {
					t = map[string]float64{}
					perfBytesTotals[p] = t
				}
				t["scm_"+kind+"_requests"]++
				t["scm_"+kind+"_bytes_in"] += in
				t["scm_"+kind+"_bytes_out"] += outB
			}
		}
		_ = f.Close()
	}
	for p, t := range perfBytesTotals {
		if !strings.Contains(p, repoPath) {
			continue
		}
		for k, v := range t {
			out[k] += v
		}
	}
	return out
}
