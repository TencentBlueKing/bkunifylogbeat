// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"bufio"
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type benchRoundResult struct {
	scenario         string
	reliableMode     bool
	inputLines       int
	receivedLines    int
	lineBytes        int
	probeWait        time.Duration
	writeDur         time.Duration
	elapsed          time.Duration
	shutdownDur      time.Duration
	linesPerSec      float64
	mibPerSec        float64
	cpuSec           float64
	peakRSSBytes     int64
	peakBacklog      int64
	wireBytes        int64
	firstLineWait    time.Duration
	recoveryRuledOut bool
	throttled        bool
	exitOK           bool
}

func readEnvInt(name string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

// TestReliableModePerformanceComparison is a repeatable end-to-end benchmark that
// compares reliable_mode=false and reliable_mode=true for single-file and multi-file
// (concurrent) workloads using the real bkunifylogbeat binary and local mock GSE server.
//
// A separate 1-line probe task ensures the collector, pipeline and GSE output are connected
// and the cold-start backlog check runs with negligible data before the measured log files
// are created and written continuously from an empty state.
//
// Enable with:
//
//	BKUNIFYLOGBEAT_PERF_BENCH=1 go test -v -run '^TestReliableModePerformanceComparison$' -timeout=15m ./beater
func TestReliableModePerformanceComparison(t *testing.T) {
	if os.Getenv("BKUNIFYLOGBEAT_PERF_BENCH") != "1" {
		t.Skip("set BKUNIFYLOGBEAT_PERF_BENCH=1 to run reliable mode performance comparison")
	}

	rounds := readEnvInt("BKUNIFYLOGBEAT_BENCH_ROUNDS", 3)
	if rounds == 0 {
		rounds = 1
	}
	warmup := readEnvInt("BKUNIFYLOGBEAT_BENCH_WARMUP", 1)
	lineBytes := readEnvInt("BKUNIFYLOGBEAT_BENCH_LINE_BYTES", 256)
	packageCount := readEnvInt("BKUNIFYLOGBEAT_BENCH_PACKAGE_COUNT", 100)
	queueEvents := readEnvInt("BKUNIFYLOGBEAT_BENCH_QUEUE_EVENTS", 1024)
	multiFiles := readEnvInt("BKUNIFYLOGBEAT_BENCH_FILES", 4)
	// Keep total measured lines fixed at 100,000 for both single-file and multi-file scenarios,
	// and make each file's line count a multiple of packageCount to avoid Sender's 1s tail ticker.
	const totalLines = 100000

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "bkunifylogbeat")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = ".."
	buildCmd.Env = os.Environ()
	buildOut, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "go build failed:\n%s", string(buildOut))

	prefixLen := len("bench-000000-")
	require.Greater(t, lineBytes, prefixLen+1)
	pad := strings.Repeat("x", lineBytes-prefixLen-1)
	makeLine := func(seq int) []byte {
		return []byte(fmt.Sprintf("bench-%06d-%s\n", seq, pad))
	}
	makeProbeLine := func() []byte {
		return []byte(fmt.Sprintf("probe-000000-%s\n", pad))
	}

	scenarios := []struct {
		name             string
		files            int
		bulkLinesPerFile int
	}{
		{name: "single_file", files: 1, bulkLinesPerFile: (totalLines / 1 / packageCount) * packageCount},
		{name: "multi_file", files: multiFiles, bulkLinesPerFile: (totalLines / multiFiles / packageCount) * packageCount},
	}
	for _, sc := range scenarios {
		if sc.bulkLinesPerFile <= packageCount || sc.bulkLinesPerFile%packageCount != 0 {
			t.Fatalf("invalid bulkLinesPerFile=%d for %s", sc.bulkLinesPerFile, sc.name)
		}
	}

	runOneRound := func(scenario string, numFiles, bulkLinesPerFile int, reliable bool) benchRoundResult {
		baseDir := t.TempDir()
		dataDir := filepath.Join(baseDir, "data")
		logDir := filepath.Join(baseDir, "logs")
		targetDir := filepath.Join(baseDir, "targets")
		confDir := filepath.Join(baseDir, "conf.d")
		pidPath := filepath.Join(baseDir, "bkunifylogbeat.pid")
		require.NoError(t, os.MkdirAll(dataDir, 0o755))
		require.NoError(t, os.MkdirAll(logDir, 0o755))
		require.NoError(t, os.MkdirAll(targetDir, 0o755))
		require.NoError(t, os.MkdirAll(confDir, 0o755))

		// Probe task (package_count=1) lets cold-start check run with 1 line and flushes immediately.
		probeLog := filepath.Join(targetDir, "probe.log")
		require.NoError(t, os.WriteFile(probeLog, makeProbeLine(), 0o600))
		probeConf := filepath.Join(confDir, "00_probe.conf")
		require.NoError(t, os.WriteFile(probeConf, []byte(fmt.Sprintf(`local:
  - dataid: 8900
    paths:
      - %s
    tail_files: false
    package_count: 1
    scan_frequency: 20ms
    backoff: 10ms
    max_backoff: 50ms
`, probeLog)), 0o600))

		// Target files are created empty before startup so harvesters discover them in the
		// initial scan (avoiding the upstream FileHarvester 3s first-read ticker skewing the
		// measured window), while the actual bulk lines are written only after the probe
		// round-trip confirms the pipeline and GSE output are live.
		targetLogs := make([]string, 0, numFiles)
		var pathsYAML strings.Builder
		for i := 0; i < numFiles; i++ {
			p := filepath.Join(targetDir, fmt.Sprintf("app-%d.log", i))
			targetLogs = append(targetLogs, p)
			require.NoError(t, os.WriteFile(p, nil, 0o600))
			fmt.Fprintf(&pathsYAML, "      - %s\n", p)
		}
		benchConf := filepath.Join(confDir, "10_bench.conf")
		require.NoError(t, os.WriteFile(benchConf, []byte(fmt.Sprintf(`local:
  - dataid: 8901
    paths:
%s    tail_files: false
    package_count: %d
    scan_frequency: 20ms
    backoff: 10ms
    max_backoff: 50ms
`, pathsYAML.String(), packageCount)), 0o600))

		allowConn := &atomic.Bool{}
		allowConf := &atomic.Bool{}
		allowConn.Store(true)
		allowConf.Store(true)
		sockPath, frames, _, _ := makeTempUnixMockGSE(t, allowConn, allowConf)

		var receivedProbeLines atomic.Int64
		var receivedLines atomic.Int64
		var receivedPayloadBytes atomic.Int64
		var firstBulkRecvAt atomic.Int64
		stopDrain := make(chan struct{})
		var drainWG sync.WaitGroup
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			for {
				select {
				case <-stopDrain:
					return
				case payload := <-frames:
					receivedPayloadBytes.Add(int64(len(payload)))
					receivedProbeLines.Add(int64(bytes.Count(payload, []byte("probe-"))))
					if n := bytes.Count(payload, []byte("bench-")); n > 0 {
						if receivedLines.Add(int64(n)) == int64(n) {
							firstBulkRecvAt.Store(time.Now().UnixNano())
						}
					}
				}
			}
		}()

		reliableBlock := "  reliable_mode: false\n"
		if reliable {
			reliableBlock = "  reliable_mode: true\n  rate_limit:\n    recovery_bytes_per_sec: 10485760\n"
		}
		logLevel := strings.TrimSpace(os.Getenv("BKUNIFYLOGBEAT_BENCH_LOG_LEVEL"))
		if logLevel == "" {
			logLevel = "warning"
		}
		mainConf := filepath.Join(baseDir, "bkunifylogbeat.conf")
		require.NoError(t, os.WriteFile(mainConf, []byte(fmt.Sprintf(`logging.level: %s
max_procs: 1
output.bkpipe_multi:
  endpoint: %s
  hostip: 127.0.0.1
  cloudid: 0
%s  dialtimeout: 2s
  retrymaxinterval: 200ms
path.logs: %s
path.data: %s
path.pid: %s
seccomp:
  enabled: false
processors:
  - drop_event:
      when:
        not:
          has_fields: ["dataid"]
queue:
  mem:
    events: %d
    flush.min_events: 0
    flush.timeout: 50ms
bkunifylogbeat:
  registry.flush: 200ms
  file_identifier: inode
  multi_config:
    - path: %s
      file_pattern: "*.conf"
`, logLevel, sockPath, reliableBlock, logDir, dataDir, pidPath, queueEvents, confDir)), 0o600))

		var logMu sync.Mutex
		var procLogs bytes.Buffer
		writer := &syncWriter{mu: &logMu, buf: &procLogs}
		cmd := exec.Command(binPath, "-c", mainConf)
		cmd.Stdout = writer
		cmd.Stderr = writer
		require.NoError(t, cmd.Start())
		cleanupProc := func() {
			if cmd.Process != nil && cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
		}

		// Wait for probe line to confirm collector, pipeline and GSE output are live and
		// cold-start check executed while backlog was negligible.
		probeStart := time.Now()
		probeDeadline := time.Now().Add(10 * time.Second)
		for receivedProbeLines.Load() < 1 {
			if time.Now().After(probeDeadline) {
				cleanupProc()
				logMu.Lock()
				snapshot := procLogs.String()
				logMu.Unlock()
				t.Fatalf("timed out waiting for probe line on %s reliable=%v:\n%s", scenario, reliable, snapshot)
			}
			time.Sleep(5 * time.Millisecond)
		}
		probeWait := time.Since(probeStart)

		// Create target files and write all bulk lines continuously from empty files.
		perFileBulk := bulkLinesPerFile
		totalBulk := numFiles * perFileBulk
		seq := 1000
		writtenBytes := int64(0)
		var peakBacklog atomic.Int64
		bulkStart := time.Now()

		openFiles := make([]*os.File, numFiles)
		bufs := make([]*bufio.Writer, numFiles)
		for i, p := range targetLogs {
			f, createErr := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			require.NoError(t, createErr)
			openFiles[i] = f
			bufs[i] = bufio.NewWriterSize(f, 64*1024)
		}

		chunkLines := packageCount
		var writeErr error
		for i := 0; i < perFileBulk && writeErr == nil; i += chunkLines {
			for fi := 0; fi < numFiles && writeErr == nil; fi++ {
				n := chunkLines
				if i+n > perFileBulk {
					n = perFileBulk - i
				}
				for k := 0; k < n; k++ {
					seq++
					if _, writeErr = bufs[fi].Write(makeLine(seq)); writeErr != nil {
						break
					}
				}
				if writeErr == nil {
					writeErr = bufs[fi].Flush()
				}
				writtenBytes += int64(n) * int64(lineBytes)
				backlog := writtenBytes - receivedLines.Load()*int64(lineBytes)
				if backlog < 0 {
					backlog = 0
				}
				for {
					cur := peakBacklog.Load()
					if backlog <= cur || peakBacklog.CompareAndSwap(cur, backlog) {
						break
					}
				}
			}
		}
		for _, f := range openFiles {
			_ = f.Close()
		}
		require.NoError(t, writeErr)
		writeDur := time.Since(bulkStart)

		expectedTotalLines := int64(totalBulk)
		stopSample := make(chan struct{})
		var sampleWG sync.WaitGroup
		sampleWG.Add(1)
		go func() {
			defer sampleWG.Done()
			ticker := time.NewTicker(2 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSample:
					return
				case <-ticker.C:
					backlog := writtenBytes - receivedLines.Load()*int64(lineBytes)
					if backlog < 0 {
						backlog = 0
					}
					for {
						cur := peakBacklog.Load()
						if backlog <= cur || peakBacklog.CompareAndSwap(cur, backlog) {
							break
						}
					}
				}
			}
		}()

		drainDeadline := time.Now().Add(60 * time.Second)
		for receivedLines.Load() < expectedTotalLines {
			if time.Now().After(drainDeadline) {
				close(stopSample)
				sampleWG.Wait()
				cleanupProc()
				logMu.Lock()
				snapshot := procLogs.String()
				logMu.Unlock()
				t.Fatalf("timed out draining %s reliable=%v: received=%d expected=%d:\n%s", scenario, reliable, receivedLines.Load(), expectedTotalLines, snapshot)
			}
			time.Sleep(1 * time.Millisecond)
		}
		elapsed := time.Since(bulkStart)
		close(stopSample)
		sampleWG.Wait()

		stopWall := time.Now()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()
		var waitErr error
		select {
		case waitErr = <-waitDone:
		case <-time.After(15 * time.Second):
			cleanupProc()
			t.Fatalf("collector did not exit after SIGTERM on %s reliable=%v", scenario, reliable)
		}
		shutdownDur := time.Since(stopWall)

		var cpuSec float64
		var peakRSSBytes int64
		if cmd.ProcessState != nil {
			if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && usage != nil {
				cpuSec = float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
				peakRSSBytes = int64(usage.Maxrss)
				if runtime.GOOS != "darwin" {
					// Linux reports ru_maxrss in KiB.
					peakRSSBytes *= 1024
				}
			}
		}

		close(stopDrain)
		drainWG.Wait()

		logMu.Lock()
		logs := procLogs.String()
		logMu.Unlock()
		if os.Getenv("BKUNIFYLOGBEAT_BENCH_LOG") == "1" {
			t.Logf("=== collector logs (%s reliable=%v) ===\n%s", scenario, reliable, logs)
			entries, _ := os.ReadDir(logDir)
			for _, entry := range entries {
				data, _ := os.ReadFile(filepath.Join(logDir, entry.Name()))
				if len(data) > 8000 {
					data = data[len(data)-8000:]
				}
				t.Logf("=== log file %s ===\n%s", entry.Name(), string(data))
			}
		}

		firstLineWait := elapsed
		if firstAt := firstBulkRecvAt.Load(); firstAt > 0 {
			firstLineWait = time.Unix(0, firstAt).Sub(bulkStart)
		}
		exitOK := waitErr == nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0
		recoveryHit := strings.Contains(logs, "recovery throttling activated") ||
			strings.Contains(logs, "flowlimiter exited recovery throttling") ||
			strings.Contains(logs, "flowlimiter force-exited recovery throttling")
		require.True(t, exitOK, "unexpected exit on %s reliable=%v waitErr=%v logs:\n%s", scenario, reliable, waitErr, logs)
		require.Equal(t, expectedTotalLines, receivedLines.Load(), "received line count must match input")
		require.False(t, recoveryHit, "recovery throttling should not trigger in steady-state run:\n%s", logs)
		linesPerSec := float64(totalBulk) / elapsed.Seconds()
		mibPerSec := float64(totalBulk*lineBytes) / (1024 * 1024) / elapsed.Seconds()
		wireBytes := receivedPayloadBytes.Load()
		// Reliable template configures recovery_bytes_per_sec=10 MiB/s with omitted
		// burst_bytes, so effective burst equals 10 MiB. A full token bucket plus elapsed
		// time sets a hard upper bound on bytes deliverable while recovery throttling is
		// active; finishing faster than that lower-bound duration mathematically rules
		// out active recovery throttling. Info activation logs are suppressed at warning
		// level, so this bound plus any warning/error log lines verify no throttling.
		const recoveryRateBytes = int64(10 * 1024 * 1024)
		const recoveryBurstBytes = recoveryRateBytes
		recoveryRuledOut := !reliable
		if reliable {
			overBurst := wireBytes - recoveryBurstBytes
			if overBurst <= 0 {
				recoveryRuledOut = true
			} else {
				minThrottleDur := time.Duration(float64(overBurst) / float64(recoveryRateBytes) * float64(time.Second))
				recoveryRuledOut = elapsed < minThrottleDur
			}
		}
		throttled := recoveryHit || (reliable && !recoveryRuledOut)

		return benchRoundResult{
			scenario:         scenario,
			reliableMode:     reliable,
			inputLines:       int(expectedTotalLines),
			receivedLines:    int(receivedLines.Load()),
			lineBytes:        lineBytes,
			probeWait:        probeWait,
			writeDur:         writeDur,
			elapsed:          elapsed,
			shutdownDur:      shutdownDur,
			linesPerSec:      linesPerSec,
			mibPerSec:        mibPerSec,
			cpuSec:           cpuSec,
			peakRSSBytes:     peakRSSBytes,
			peakBacklog:      peakBacklog.Load(),
			wireBytes:        wireBytes,
			firstLineWait:    firstLineWait,
			recoveryRuledOut: recoveryRuledOut,
			throttled:        throttled,
			exitOK:           exitOK,
		}
	}

	// Optional scenario filter for quick debugging, e.g. BKUNIFYLOGBEAT_BENCH_SCENARIOS=single_file
	if filter := strings.TrimSpace(os.Getenv("BKUNIFYLOGBEAT_BENCH_SCENARIOS")); filter != "" {
		want := make(map[string]bool)
		for _, part := range strings.Split(filter, ",") {
			want[strings.TrimSpace(part)] = true
		}
		filtered := scenarios[:0]
		for _, sc := range scenarios {
			if want[sc.name] {
				filtered = append(filtered, sc)
			}
		}
		scenarios = filtered
	}

	t.Logf("Benchmark environment: GOOS=%s GOARCH=%s NumCPU=%d GOMAXPROCS=%d lineBytes=%d packageCount=%d queueEvents=%d multiFiles=%d warmup=%d rounds=%d",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), lineBytes, packageCount, queueEvents, multiFiles, warmup, rounds)

	// Warmup rounds per (scenario, mode).
	for _, sc := range scenarios {
		for _, reliable := range []bool{false, true} {
			for r := 0; r < warmup; r++ {
				_ = runOneRound(sc.name, sc.files, sc.bulkLinesPerFile, reliable)
			}
		}
	}

	type summary struct {
		results []benchRoundResult
	}
	summaries := make(map[string]*summary)
	for _, sc := range scenarios {
		for _, reliable := range []bool{false, true} {
			key := fmt.Sprintf("%s|%v", sc.name, reliable)
			s := &summary{}
			summaries[key] = s
			for r := 0; r < rounds; r++ {
				res := runOneRound(sc.name, sc.files, sc.bulkLinesPerFile, reliable)
				s.results = append(s.results, res)
				t.Logf("[raw] %s reliable=%v round=%d bulk=%d probeWait=%s write=%s firstLine=%s elapsed=%s shutdown=%s lines/s=%.0f MiB/s=%.2f wireMiB/s=%.2f cpu=%.3fs peakRSS=%.1fMiB peakBacklog=%.2fMiB input/recv=%d/%d recoveryRuledOut=%v throttled=%v exitOK=%v",
					res.scenario, res.reliableMode, r+1, res.inputLines,
					res.probeWait.Truncate(time.Millisecond), res.writeDur.Truncate(time.Millisecond),
					res.firstLineWait.Truncate(time.Millisecond),
					res.elapsed.Truncate(time.Millisecond), res.shutdownDur.Truncate(time.Millisecond),
					res.linesPerSec, res.mibPerSec, float64(res.wireBytes)/(1024*1024)/res.elapsed.Seconds(), res.cpuSec,
					float64(res.peakRSSBytes)/(1024*1024), float64(res.peakBacklog)/(1024*1024),
					res.inputLines, res.receivedLines, res.recoveryRuledOut, res.throttled, res.exitOK)
			}
		}
	}

	mean := func(vals []float64) float64 {
		if len(vals) == 0 {
			return 0
		}
		var sum float64
		for _, v := range vals {
			sum += v
		}
		return sum / float64(len(vals))
	}
	median := func(vals []float64) float64 {
		if len(vals) == 0 {
			return 0
		}
		cp := append([]float64(nil), vals...)
		sort.Float64s(cp)
		mid := len(cp) / 2
		if len(cp)%2 == 1 {
			return cp[mid]
		}
		return (cp[mid-1] + cp[mid]) / 2
	}

	t.Logf("\n| Scenario | reliable_mode | Rounds | Bulk Lines | Lines/s (mean) | MiB/s (mean) | CPU s (mean) | Peak RSS MiB | Peak Backlog MiB | Input/Recv Lines | Recovery Ruled Out | Throttled |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|")
	byScenario := make(map[string]map[bool]benchRoundResult)
	for _, sc := range scenarios {
		byScenario[sc.name] = make(map[bool]benchRoundResult)
		for _, reliable := range []bool{false, true} {
			key := fmt.Sprintf("%s|%v", sc.name, reliable)
			resList := summaries[key].results
			lps := make([]float64, 0, len(resList))
			mib := make([]float64, 0, len(resList))
			cpu := make([]float64, 0, len(resList))
			rss := make([]float64, 0, len(resList))
			backlog := make([]float64, 0, len(resList))
			anyThrottled := false
			allRuledOut := true
			for _, r := range resList {
				lps = append(lps, r.linesPerSec)
				mib = append(mib, r.mibPerSec)
				cpu = append(cpu, r.cpuSec)
				rss = append(rss, float64(r.peakRSSBytes)/(1024*1024))
				backlog = append(backlog, float64(r.peakBacklog)/(1024*1024))
				anyThrottled = anyThrottled || r.throttled
				allRuledOut = allRuledOut && r.recoveryRuledOut
			}
			meanRes := benchRoundResult{
				linesPerSec:      mean(lps),
				mibPerSec:        mean(mib),
				cpuSec:           mean(cpu),
				peakRSSBytes:     int64(mean(rss) * 1024 * 1024),
				peakBacklog:      int64(mean(backlog) * 1024 * 1024),
				inputLines:       resList[0].inputLines,
				receivedLines:    resList[0].receivedLines,
				recoveryRuledOut: allRuledOut,
				throttled:        anyThrottled,
			}
			byScenario[sc.name][reliable] = meanRes
			t.Logf("| %s | %v | %d | %d | %.0f (med %.0f) | %.2f (med %.2f) | %.3f | %.1f | %.2f | %d/%d | %v | %v |",
				sc.name, reliable, len(resList), resList[0].inputLines,
				meanRes.linesPerSec, median(lps),
				meanRes.mibPerSec, median(mib),
				meanRes.cpuSec,
				float64(meanRes.peakRSSBytes)/(1024*1024),
				float64(meanRes.peakBacklog)/(1024*1024),
				resList[0].inputLines,
				resList[0].receivedLines,
				allRuledOut,
				anyThrottled)
		}
	}
	for _, sc := range scenarios {
		off := byScenario[sc.name][false]
		on := byScenario[sc.name][true]
		lpsDelta := (on.linesPerSec - off.linesPerSec) / math.Max(off.linesPerSec, 1) * 100
		cpuDelta := (on.cpuSec - off.cpuSec) / math.Max(off.cpuSec, 0.0001) * 100
		rssDelta := float64(on.peakRSSBytes-off.peakRSSBytes) / (1024 * 1024)
		t.Logf("Delta %s (reliable=true vs false): throughput %.2f%% (%.0f -> %.0f lines/s, %.2f -> %.2f MiB/s), CPU %.2f%% (%.3f -> %.3f s), Peak RSS %+.1f MiB",
			sc.name, lpsDelta, off.linesPerSec, on.linesPerSec, off.mibPerSec, on.mibPerSec, cpuDelta, off.cpuSec, on.cpuSec, rssDelta)
	}
}
