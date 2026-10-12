// cgperf: hardware counters for every process in a cgroup (a scoring job's container), from the
// host, so a run whose caches thrash under contention can be told apart from a clean one.
//
//	cgperf -check                  can this binary open cgroup counters? (exit 0 / 1 with the reason)
//	cgperf <cgroup dir> <out.json> count until SIGTERM/SIGINT, then write the totals
//
// Counting a cgroup is CPU-wide (perf_event_open with PERF_FLAG_PID_CGROUP, one counter per CPU),
// so it needs CAP_PERFMON (or kernel.perf_event_paranoid <= 0). Give it to this binary only:
//
//	sudo setcap cap_perfmon+ep cgperf
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	perfTypeHardware  = 0
	perfFlagPidCgroup = 1 << 2
	readTotalTimes    = 1 | 2 // PERF_FORMAT_TOTAL_TIME_ENABLED | _RUNNING: scale for multiplexing
	flagExcludeHV     = 1 << 6
)

var events = []struct {
	name   string
	config uint64
}{{"cycles", 0}, {"instructions", 1}, {"cache_refs", 2}, {"cache_misses", 3}}

func open(config uint64, cgfd, cpu int) (int, error) {
	var attr [128]byte // struct perf_event_attr: type, size, config, ..., read_format @32, flags @40
	binary.LittleEndian.PutUint32(attr[0:], perfTypeHardware)
	binary.LittleEndian.PutUint32(attr[4:], uint32(len(attr)))
	binary.LittleEndian.PutUint64(attr[8:], config)
	binary.LittleEndian.PutUint64(attr[32:], readTotalTimes)
	binary.LittleEndian.PutUint64(attr[40:], flagExcludeHV)
	fd, _, errno := syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&attr[0])),
		uintptr(cgfd), uintptr(cpu), ^uintptr(0), perfFlagPidCgroup, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// read: the count scaled by enabled/running time (the kernel multiplexes when events outnumber counters)
func read(fd int) (float64, error) {
	var b [24]byte
	if _, err := syscall.Read(fd, b[:]); err != nil {
		return 0, err
	}
	v, en, run := binary.LittleEndian.Uint64(b[0:]), binary.LittleEndian.Uint64(b[8:]), binary.LittleEndian.Uint64(b[16:])
	if run == 0 {
		return 0, nil
	}
	return float64(v) * float64(en) / float64(run), nil
}

func ownCgroup() string {
	b, _ := os.ReadFile("/proc/self/cgroup") // cgroup v2: "0::/path"
	return "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(b), "0::"))
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-check" {
		cg, err := os.Open(ownCgroup())
		if err == nil {
			var fd int
			if fd, err = open(0, int(cg.Fd()), 0); err == nil {
				syscall.Close(fd)
				fmt.Println("ok")
				return
			}
		}
		fmt.Fprintf(os.Stderr, "cgperf: cannot count a cgroup (%v): sudo setcap cap_perfmon+ep %s\n", err, os.Args[0])
		os.Exit(1)
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: cgperf -check | cgperf <cgroup dir> <out.json>")
		os.Exit(2)
	}
	cg, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "cgperf:", err)
		os.Exit(1)
	}
	fds := map[string][]int{}
	for _, e := range events {
		for cpu := 0; cpu < runtime.NumCPU(); cpu++ {
			fd, err := open(e.config, int(cg.Fd()), cpu)
			if err != nil {
				fmt.Fprintf(os.Stderr, "cgperf: %s on cpu %d: %v\n", e.name, cpu, err)
				os.Exit(1)
			}
			fds[e.name] = append(fds[e.name], fd)
		}
	}
	t0 := time.Now()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	out := map[string]any{"seconds": time.Since(t0).Seconds(), "cpus": runtime.NumCPU()}
	tot := map[string]float64{}
	for name, list := range fds {
		for _, fd := range list {
			v, _ := read(fd)
			tot[name] += v
		}
		out[name] = tot[name]
	}
	if tot["cycles"] > 0 {
		out["ipc"] = tot["instructions"] / tot["cycles"]
	}
	if tot["cache_refs"] > 0 {
		out["cache_miss_rate"] = tot["cache_misses"] / tot["cache_refs"]
	}
	b, _ := json.MarshalIndent(out, "", " ")
	if err := os.WriteFile(os.Args[2], append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "cgperf:", err)
		os.Exit(1)
	}
}
