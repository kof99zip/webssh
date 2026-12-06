package main

import (
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// One round-trip pulls everything: /proc/stat, meminfo, net/dev, df, os-release.
// Written as sh -s so we never depend on bash or a login shell.
const statScript = `echo "#LOAD"; cat /proc/loadavg 2>/dev/null
echo "#UP"; cat /proc/uptime 2>/dev/null
echo "#CPU"; grep '^cpu ' /proc/stat 2>/dev/null
echo "#MEM"; cat /proc/meminfo 2>/dev/null
echo "#NET"; cat /proc/net/dev 2>/dev/null
echo "#DISK"; df -kP 2>/dev/null
echo "#OS"; ( . /etc/os-release 2>/dev/null; echo "${PRETTY_NAME:-unknown}" )
echo "#KERNEL"; uname -r 2>/dev/null
echo "#CPUINFO"; grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2
echo "#NPROC"; nproc 2>/dev/null || grep -c ^processor /proc/cpuinfo 2>/dev/null
echo "#WHO"; who 2>/dev/null | head -5
echo "#TOP"; ps -eo pcpu=,pmem=,comm= --sort=-pcpu 2>/dev/null | head -6
echo "#END"
`

type cpuTimes struct {
	user, nice, sys, idle, iowait, irq, softirq, steal uint64
}

func (c cpuTimes) total() uint64 {
	return c.user + c.nice + c.sys + c.idle + c.iowait + c.irq + c.softirq + c.steal
}
func (c cpuTimes) busy() uint64 { return c.total() - c.idle - c.iowait }

type DiskUse struct {
	Mount string  `json:"mount"`
	Total uint64  `json:"total"`
	Used  uint64  `json:"used"`
	Free  uint64  `json:"free"`
	Pct   float64 `json:"pct"`
}

type HostStats struct {
	OK         bool       `json:"ok"`
	Error      string     `json:"error,omitempty"`
	Fetched    int64      `json:"fetched"`
	Load       [3]float64 `json:"load"`
	LoadRaw    string     `json:"loadRaw"`
	Uptime     float64    `json:"uptime"`
	CPUUsage   float64    `json:"cpuUsage"`
	CPUCores   int        `json:"cpuCores"`
	CPUModel   string     `json:"cpuModel"`
	MemTotal   uint64     `json:"memTotal"`
	MemUsed    uint64     `json:"memUsed"`
	MemAvail   uint64     `json:"memAvail"`
	MemPct     float64    `json:"memPct"`
	SwapTotal  uint64     `json:"swapTotal"`
	SwapUsed   uint64     `json:"swapUsed"`
	Disks      []DiskUse  `json:"disks"`
	NetIn      uint64     `json:"netIn"`
	NetOut     uint64     `json:"netOut"`
	NetInRate  float64    `json:"netInRate"`
	NetOutRate float64    `json:"netOutRate"`
	OS         string     `json:"os"`
	Kernel     string     `json:"kernel"`
	Users      []string   `json:"users"`
	Top        []string   `json:"top"`

	cpu cpuTimes
}

type sample struct {
	t     time.Time
	cpu   cpuTimes
	in    uint64
	out   uint64
}

type statsCache struct {
	mu   sync.Mutex
	last map[string]*HostStats
	prev map[string]sample
}

func newStatsCache() *statsCache {
	return &statsCache{last: map[string]*HostStats{}, prev: map[string]sample{}}
}

// Collect probes one host through the shared connection pool.
func (a *App) collect(hostID string, force bool) *HostStats {
	a.stats.mu.Lock()
	if !force {
		if st, ok := a.stats.last[hostID]; ok && time.Since(time.Unix(0, st.Fetched)) < 2*time.Second {
			cp := *st
			a.stats.mu.Unlock()
			return &cp
		}
	}
	a.stats.mu.Unlock()

	st := &HostStats{Fetched: time.Now().UnixNano()}
	client, err := a.pool.Get(hostID)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	out, err := runScript(client, statScript)
	if err != nil {
		st.Error = err.Error()
		a.pool.Drop(hostID)
		return st
	}

	parsed := parseStats(out)
	st.Load = parsed.Load
	st.LoadRaw = parsed.LoadRaw
	st.Uptime = parsed.Uptime
	st.MemTotal, st.MemUsed, st.MemAvail = parsed.MemTotal, parsed.MemUsed, parsed.MemAvail
	st.MemPct = parsed.MemPct
	st.SwapTotal, st.SwapUsed = parsed.SwapTotal, parsed.SwapUsed
	st.Disks = parsed.Disks
	st.NetIn, st.NetOut = parsed.NetIn, parsed.NetOut
	st.OS, st.Kernel, st.CPUModel, st.CPUCores = parsed.OS, parsed.Kernel, parsed.CPUModel, parsed.CPUCores
	st.Users, st.Top = parsed.Users, parsed.Top
	st.OK = true

	now := time.Now()
	a.stats.mu.Lock()
	if p, ok := a.stats.prev[hostID]; ok {
		dt := now.Sub(p.t).Seconds()
		if dt > 0 {
			if dtot := parsed.cpu.total() - p.cpu.total(); dtot > 0 {
				dbusy := parsed.cpu.busy() - p.cpu.busy()
				st.CPUUsage = float64(dbusy) / float64(dtot) * 100
			}
			if parsed.NetIn >= p.in {
				st.NetInRate = float64(parsed.NetIn-p.in) / dt
			}
			if parsed.NetOut >= p.out {
				st.NetOutRate = float64(parsed.NetOut-p.out) / dt
			}
		}
	} else if parsed.cpu.total() > 0 {
		c := parsed.cpu
		st.CPUUsage = float64(c.busy()) / float64(c.total()) * 100
	}
	a.stats.prev[hostID] = sample{t: now, cpu: parsed.cpu, in: parsed.NetIn, out: parsed.NetOut}
	a.stats.last[hostID] = st
	a.stats.mu.Unlock()

	return st
}

func parseStats(out string) *HostStats {
	st := &HostStats{}
	section := ""
	meminfo := map[string]uint64{}

	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.HasPrefix(line, "#") {
			section = strings.TrimPrefix(line, "#")
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		switch section {
		case "LOAD":
			f := strings.Fields(line)
			if len(f) >= 3 {
				for i := 0; i < 3; i++ {
					st.Load[i], _ = strconv.ParseFloat(f[i], 64)
				}
				st.LoadRaw = strings.Join(f[:3], " / ")
			}
		case "UP":
			f := strings.Fields(line)
			if len(f) >= 1 {
				st.Uptime, _ = strconv.ParseFloat(f[0], 64)
			}
		case "CPU":
			f := strings.Fields(line)
			if len(f) > 0 && f[0] == "cpu" {
				g := func(i int) uint64 {
					if i < len(f) {
						v, _ := strconv.ParseUint(f[i], 10, 64)
						return v
					}
					return 0
				}
				st.cpu = cpuTimes{g(1), g(2), g(3), g(4), g(5), g(6), g(7), g(8)}
			}
		case "MEM":
			f := strings.Fields(line)
			if len(f) >= 2 {
				key := strings.TrimSuffix(f[0], ":")
				v, _ := strconv.ParseUint(f[1], 10, 64)
				meminfo[key] = v * 1024
			}
		case "NET":
			f := strings.Fields(line)
			// /proc/net/dev: iface: rx_bytes ... tx_bytes  (colon may be glued)
			if len(f) >= 10 && !strings.HasPrefix(f[0], "Inter-") && !strings.HasPrefix(f[0], "face") {
				iface := strings.TrimSuffix(f[0], ":")
				if iface == "lo" {
					continue
				}
				rx, err1 := strconv.ParseUint(f[1], 10, 64)
				tx, err2 := strconv.ParseUint(f[9], 10, 64)
				if err1 == nil && err2 == nil {
					st.NetIn += rx
					st.NetOut += tx
				}
			}
		case "DISK":
			f := strings.Fields(line)
			if len(f) >= 6 {
				if f[0] == "Filesystem" || strings.HasPrefix(f[0], "tmpfs") ||
					strings.HasPrefix(f[0], "devtmpfs") || strings.HasPrefix(f[0], "overlay") {
					continue
				}
				total, e1 := strconv.ParseUint(f[1], 10, 64)
				used, e2 := strconv.ParseUint(f[2], 10, 64)
				free, e3 := strconv.ParseUint(f[3], 10, 64)
				if e1 != nil || e2 != nil || e3 != nil {
					continue
				}
				pct, _ := strconv.ParseFloat(strings.TrimSuffix(f[4], "%"), 64)
				st.Disks = append(st.Disks, DiskUse{
					Mount: f[5], Total: total * 1024, Used: used * 1024,
					Free: free * 1024, Pct: pct,
				})
			}
		case "OS":
			st.OS = strings.TrimSpace(line)
		case "KERNEL":
			st.Kernel = strings.TrimSpace(line)
		case "CPUINFO":
			st.CPUModel = strings.Join(strings.Fields(line), " ")
		case "NPROC":
			st.CPUCores, _ = strconv.Atoi(strings.TrimSpace(line))
		case "WHO":
			if s := strings.Join(strings.Fields(line), " "); s != "" {
				st.Users = append(st.Users, s)
			}
		case "TOP":
			if s := strings.Join(strings.Fields(line), " "); s != "" {
				st.Top = append(st.Top, s)
			}
		}
	}

	st.MemTotal = meminfo["MemTotal"]
	st.MemAvail = meminfo["MemAvailable"]
	if st.MemAvail == 0 {
		st.MemAvail = meminfo["MemFree"] + meminfo["Buffers"] + meminfo["Cached"]
	}
	if st.MemTotal > 0 {
		st.MemUsed = st.MemTotal - st.MemAvail
		st.MemPct = float64(st.MemUsed) / float64(st.MemTotal) * 100
	}
	if sw := meminfo["SwapTotal"]; sw > 0 {
		st.SwapTotal = sw
		st.SwapUsed = sw - meminfo["SwapFree"]
	}
	return st
}

// runScript pipes a script into `sh -s` over a fresh channel.
func runScript(c *ssh.Client, script string) (string, error) {
	sess, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return "", err
	}
	go func() {
		_, _ = stdin.Write([]byte(script))
		_ = stdin.Close()
	}()
	out, err := sess.CombinedOutput("sh -s")
	if err != nil && len(out) == 0 {
		return "", err
	}
	return string(out), nil
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func (a *App) handleStats(w http.ResponseWriter, r *http.Request) {
	ids := r.URL.Query()["host"]
	force := r.URL.Query().Get("force") == "1"
	if len(ids) == 0 {
		for _, h := range a.store.ListHosts() {
			ids = append(ids, h.ID)
		}
	}
	if len(ids) > 80 {
		ids = ids[:80]
	}
	result := make(map[string]*HostStats, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			st := a.collect(id, force)
			mu.Lock()
			result[id] = st
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	writeJSON(w, 200, result)
}

func (a *App) handleRuntimeStats(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	a.hub.mu.Lock()
	n, alive := len(a.hub.sessions), 0
	for _, s := range a.hub.sessions {
		if s.Attached() > 0 {
			alive++
		}
	}
	a.hub.mu.Unlock()
	a.pool.mu.Lock()
	pc := len(a.pool.m)
	a.pool.mu.Unlock()
	writeJSON(w, 200, map[string]any{
		"goroutines": runtime.NumGoroutine(),
		"heapMB":     float64(ms.HeapAlloc) / 1048576,
		"sysMB":      float64(ms.Sys) / 1048576,
		"sessions":   n,
		"alive":      alive,
		"pooled":     pc,
		"uptime":     time.Since(startTime).Seconds(),
		"numCPU":     runtime.NumCPU(),
	})
}

func fmtBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
