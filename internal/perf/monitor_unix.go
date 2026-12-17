//go:build unix && !darwin

package perf

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"
)

func getGpuStats(ctx context.Context, every time.Duration, logger *logmon.Monitor) (chan []GpuStat, error) {
	if ch, err := tryLACT(ctx, every, logger); err == nil {
		logger.Info("using LACT for GPU monitoring")
		return ch, nil
	} else {
		logger.Debugf("LACT: %s", err.Error())
	}

	if ch, err := tryNvidiaSmi(ctx, every, logger); err == nil {
		logger.Info("using nvidia-smi for GPU monitoring")
		return ch, nil
	} else {
		logger.Debugf("nvidia-smi: %s", err.Error())
	}

	if ch, err := tryRocmSmi(ctx, every, logger); err == nil {
		logger.Info("using rocm-smi for GPU monitoring")
		return ch, nil
	} else {
		logger.Debugf("rocm-smi: %s", err.Error())
	}

	if ch, err := trySysfs(ctx, every, logger); err == nil {
		logger.Info("using sysfs for GPU monitoring")
		return ch, nil
	} else {
		logger.Debugf("sysfs: %s", err.Error())
	}

	return nil, ErrNoGpuTool
}

func readLACTStats(socketPath string, logger *logmon.Monitor) []GpuStat {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			logger.Debugf("LACT close: %v", closeErr)
		}
	}()
	if dlErr := conn.SetDeadline(time.Now().Add(5 * time.Second)); dlErr != nil {
		logger.Debugf("LACT SetDeadline: %v", dlErr)
		return nil
	}

	devices, err := lactListDevices(conn)
	if err != nil {
		return nil
	}

	stats := make([]GpuStat, 0, len(devices))
	for i, d := range devices {
		stat, err := lactGetDeviceStats(conn, d.ID, d.Name, i)
		if err != nil || stat.MemTotalMB == 0 {
			continue
		}
		stats = append(stats, stat)
	}
	return stats
}

func tryLACT(ctx context.Context, every time.Duration, logger *logmon.Monitor) (chan []GpuStat, error) {
	socketPath := lactSocketPath()
	if socketPath == "" {
		return nil, ErrNoGpuTool
	}

	conn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to LACT socket: %w", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, fmt.Errorf("cannot set deadline on LACT socket: %w", err)
	}

	devices, err := lactListDevices(conn)
	if err != nil {
		return nil, fmt.Errorf("LACT ListDevices failed: %w", err)
	}

	if len(devices) == 0 {
		return nil, fmt.Errorf("LACT returned no devices")
	}

	ch := make(chan []GpuStat, 1)

	go func() {
		defer close(ch)
		ticker := time.NewTicker(every)
		defer ticker.Stop()

		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				socketPath := lactSocketPath()
				if socketPath == "" {
					continue
				}

				stats := readLACTStats(socketPath, logger)
				if len(stats) > 0 {
					select {
					case ch <- stats:
					default:
					}
				}
			}
		}
	}()

	return ch, nil
}

func tryNvidiaSmi(ctx context.Context, every time.Duration, logger *logmon.Monitor) (chan []GpuStat, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, ErrNoGpuTool
	}

	sec := int(every.Seconds())
	if sec < 1 {
		sec = 1
	}

	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=index,name,uuid,temperature.gpu,utilization.gpu,memory.used,memory.total,fan.speed,power.draw",
		"--format=csv,noheader,nounits",
		"--loop", fmt.Sprintf("%d", sec),
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi stdout pipe failed: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("nvidia-smi start failed: %w", err)
	}

	ch := make(chan []GpuStat, 1)

	go func() {
		defer close(ch)

		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}

			stat := ParseNvidiaSmiLine(line)
			if stat != nil {
				select {
				case ch <- []GpuStat{*stat}:
				default:
				}
			}
		}
		if err := cmd.Wait(); err != nil && ctx.Err() == nil {
			logger.Errorf("nvidia-smi exited: %s", err.Error())
		}
	}()

	return ch, nil
}

func pollRocmSmi(ctx context.Context, logger *logmon.Monitor) []GpuStat {
	const pollTimeout = 5 * time.Second
	pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	cmd := exec.CommandContext(pollCtx, "rocm-smi", "-i", "-P", "-t", "-f", "-u", "--showmemuse", "--showmeminfo", "vram", "--showproductname", "--csv")
	out, err := cmd.Output()
	timedOut := pollCtx.Err() == context.DeadlineExceeded
	cancel()
	if err != nil {
		if timedOut {
			logger.Debug("rocm-smi timed out")
		}
		return nil
	}
	return parseRocmSmiOutput(out, logger)
}

func parseRocmSmiOutput(out []byte, logger *logmon.Monitor) []GpuStat {
	stats := make([]GpuStat, 0)
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	var header string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "device,") {
			header = line
			continue
		}

		stat := parseRocmSmiLine(header, line, logger)
		if stat != nil {
			stats = append(stats, *stat)
		}
	}
	return stats
}

func tryRocmSmi(ctx context.Context, every time.Duration, logger *logmon.Monitor) (chan []GpuStat, error) {
	if _, err := exec.LookPath("rocm-smi"); err != nil {
		return nil, ErrNoGpuTool
	}
	if every < time.Second {
		every = time.Second
	}

	ch := make(chan []GpuStat, 1)

	go func() {
		defer close(ch)
		ticker := time.NewTicker(every)
		defer ticker.Stop()

		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stats := pollRocmSmi(ctx, logger)
				if len(stats) > 0 {
					select {
					case ch <- stats:
					default:
					}
				}
			}
		}
	}()

	return ch, nil
}

type rocmSmiMeta struct {
	device     string
	deviceName string
	cardSeries string
	gfxVersion string
	memTotalOK bool
	memUsedOK  bool
}

type rocmColSetter func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool

func parseRocmFloat(col, val string, logger *logmon.Monitor) (float64, bool) {
	v, err := strconv.ParseFloat(val, 64)
	if err != nil {
		if logger != nil {
			logger.Debugf("rocm-smi: rejected column %q with malformed numeric value %q: %v", col, val, err)
		}
		return 0, false
	}
	return v, true
}

func parseRocmBytesToMB(col, val string, logger *logmon.Monitor) (int, bool) {
	const toMB = 1024 * 1024
	b, err := strconv.ParseUint(val, 10, 64)
	if err != nil {
		if logger != nil {
			logger.Debugf("rocm-smi: rejected column %q with malformed numeric value %q: %v", col, val, err)
		}
		return 0, false
	}
	return int(b / toMB), true
}

func setRocmPower(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
	if v, ok := parseRocmFloat(col, val, logger); ok {
		result.PowerDrawW = v
	}
	return true
}

var rocmSmiColSetters = map[string]rocmColSetter{
	"device": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		meta.device = val
		id, err := strconv.Atoi(strings.TrimPrefix(val, "card"))
		if err != nil {
			return false
		}
		result.ID = id
		return true
	},
	"Device Name": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		meta.deviceName = val
		return true
	},
	"GUID": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		result.UUID = val
		return true
	},
	"Temperature (Sensor edge) (C)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmFloat(col, val, logger); ok {
			result.TempC = int(v)
		}
		return true
	},
	"Temperature (Sensor memory) (C)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmFloat(col, val, logger); ok {
			result.VramTempC = int(v)
		}
		return true
	},
	"Fan speed (%)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmFloat(col, val, logger); ok {
			result.FanSpeedPct = v
		}
		return true
	},
	"Current Socket Graphics Package Power (W)": setRocmPower,
	"Average Graphics Package Power (W)":        setRocmPower,
	"GPU use (%)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmFloat(col, val, logger); ok {
			result.GpuUtilPct = v
		}
		return true
	},
	"VRAM Total Memory (B)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmBytesToMB(col, val, logger); ok {
			result.MemTotalMB = v
			meta.memTotalOK = true
		}
		return true
	},
	"VRAM Total Used Memory (B)": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		if v, ok := parseRocmBytesToMB(col, val, logger); ok {
			result.MemUsedMB = v
			meta.memUsedOK = true
		}
		return true
	},
	"Card Series": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		meta.cardSeries = val
		return true
	},
	"GFX Version": func(col, val string, result *GpuStat, meta *rocmSmiMeta, logger *logmon.Monitor) bool {
		meta.gfxVersion = val
		return true
	},
}

func applyRocmSmiCol(col, val string, result *GpuStat, meta *rocmSmiMeta, loggers ...*logmon.Monitor) bool {
	setter, ok := rocmSmiColSetters[col]
	if !ok {
		return true
	}
	var logger *logmon.Monitor
	if len(loggers) > 0 {
		logger = loggers[0]
	}
	return setter(col, val, result, meta, logger)
}

func formatRocmDeviceName(meta rocmSmiMeta) string {
	if meta.cardSeries != "" && meta.cardSeries != "N/A" {
		return meta.cardSeries + " " + meta.device + " (" + meta.gfxVersion + ")"
	}
	if meta.deviceName != "" && meta.deviceName != "N/A" {
		return meta.deviceName + " " + meta.device + " (" + meta.gfxVersion + ")"
	}
	return meta.device
}

func parseRocmSmiLine(header string, line string, loggers ...*logmon.Monitor) *GpuStat {
	if header == "" || line == "" {
		return nil
	}
	labels := strings.Split(header, ",")
	fields := strings.Split(line, ",")
	if len(labels) != len(fields) {
		return nil
	}

	result := &GpuStat{
		Timestamp: time.Now(),
		Vendor:    VendorAMD,
		ID:        -1,
	}
	var meta rocmSmiMeta
	var logger *logmon.Monitor
	if len(loggers) > 0 {
		logger = loggers[0]
	}

	for i, col := range labels {
		val := strings.TrimSpace(fields[i])
		if !applyRocmSmiCol(col, val, result, &meta, logger) {
			return nil
		}
	}

	if result.ID == -1 {
		return nil
	}
	if !meta.memTotalOK || !meta.memUsedOK {
		result.MemTotalMB, result.MemUsedMB = 0, 0
	}

	if result.MemTotalMB > 0 {
		result.MemUtilPct = float64(result.MemUsedMB) / float64(result.MemTotalMB) * 100
	}

	result.Name = formatRocmDeviceName(meta)
	return result
}

func lactSocketPath() string {
	if p := os.Getenv("LACT_DAEMON_SOCKET_PATH"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	rootPath := "/run/lactd.sock"
	if _, err := os.Stat(rootPath); err == nil {
		return rootPath
	}

	u, err := user.Current()
	if err != nil {
		return ""
	}
	userPath := filepath.Join("/run/user", u.Uid, "lactd.sock")
	if _, err := os.Stat(userPath); err == nil {
		return userPath
	}

	return ""
}

type lactRequest struct {
	Command string      `json:"command"`
	Args    interface{} `json:"args,omitempty"`
}

type lactResponse struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

type lactDeviceEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type lactDeviceStats struct {
	Fan struct {
		PwmCurrent *uint8 `json:"pwm_current"`
	} `json:"fan"`
	Vram struct {
		Total *uint64 `json:"total"`
		Used  *uint64 `json:"used"`
	} `json:"vram"`
	Power struct {
		Average *float64 `json:"average"`
		Current *float64 `json:"current"`
	} `json:"power"`
	Temps       map[string]lactTempEntry `json:"temps"`
	BusyPercent *uint8                   `json:"busy_percent"`
}

type lactTempEntry struct {
	Current *float64 `json:"current"`
}

func lactSendRequest(conn net.Conn, req lactRequest) (json.RawMessage, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')

	if _, err := conn.Write(data); err != nil {
		return nil, err
	}

	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}

	var resp lactResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}

	if resp.Status != "ok" {
		return nil, fmt.Errorf("LACT error: %s", string(resp.Data))
	}

	return resp.Data, nil
}

func lactListDevices(conn net.Conn) ([]lactDeviceEntry, error) {
	data, err := lactSendRequest(conn, lactRequest{Command: "list_devices"})
	if err != nil {
		return nil, err
	}

	var devices []lactDeviceEntry
	if err := json.Unmarshal(data, &devices); err != nil {
		return nil, err
	}

	return devices, nil
}

func lactExtractGpuTemp(temps map[string]lactTempEntry) int {
	if t, ok := temps["edge"]; ok && t.Current != nil {
		return int(*t.Current)
	}
	if t, ok := temps["junction"]; ok && t.Current != nil {
		return int(*t.Current)
	}
	for _, t := range temps {
		if t.Current != nil {
			return int(*t.Current)
		}
	}
	return 0
}

func lactExtractVramTemp(temps map[string]lactTempEntry) int {
	// nvidia uses "VRAM", amd "mem"
	for _, key := range []string{"mem", "VRAM"} {
		if t, ok := temps[key]; ok && t.Current != nil && *t.Current > 0 {
			return int(*t.Current)
		}
	}
	return 0
}

func lactExtractTemps(temps map[string]lactTempEntry) (int, int) {
	return lactExtractGpuTemp(temps), lactExtractVramTemp(temps)
}

func lactBuildGpuStat(stats lactDeviceStats, id string, name string, index int) GpuStat {
	var memUsedMB, memTotalMB int
	if stats.Vram.Used != nil && stats.Vram.Total != nil {
		memUsedMB = int(*stats.Vram.Used / 1024 / 1024)
		memTotalMB = int(*stats.Vram.Total / 1024 / 1024)
	}

	var memUtil float64
	if memTotalMB > 0 {
		memUtil = float64(memUsedMB) / float64(memTotalMB) * 100
	}

	var gpuUtil float64
	if stats.BusyPercent != nil {
		gpuUtil = float64(*stats.BusyPercent)
	}

	var fanSpeed float64
	if stats.Fan.PwmCurrent != nil {
		fanSpeed = float64(*stats.Fan.PwmCurrent) / 255.0 * 100.0
	}

	var powerDraw float64
	if stats.Power.Average != nil && *stats.Power.Average > 0 {
		powerDraw = *stats.Power.Average
	} else if stats.Power.Current != nil {
		powerDraw = *stats.Power.Current
	}

	tempC, vramTempC := lactExtractTemps(stats.Temps)

	return GpuStat{
		Timestamp:   time.Now(),
		ID:          index,
		Name:        name,
		UUID:        id,
		TempC:       tempC,
		VramTempC:   vramTempC,
		GpuUtilPct:  gpuUtil,
		MemUtilPct:  memUtil,
		MemUsedMB:   memUsedMB,
		MemTotalMB:  memTotalMB,
		FanSpeedPct: fanSpeed,
		PowerDrawW:  powerDraw,
	}
}

func lactGetDeviceStats(conn net.Conn, id string, name string, index int) (GpuStat, error) {
	data, err := lactSendRequest(conn, lactRequest{
		Command: "device_stats",
		Args: struct {
			ID string `json:"id"`
		}{ID: id},
	})
	if err != nil {
		return GpuStat{}, err
	}

	var stats lactDeviceStats
	if err := json.Unmarshal(data, &stats); err != nil {
		return GpuStat{}, err
	}

	return lactBuildGpuStat(stats, id, name, index), nil
}

func readSysStats() (SysStat, error) {
	cpuPcts, err := cpu.Percent(0, true)
	if err != nil {
		return SysStat{}, err
	}

	vmStat, err := mem.VirtualMemory()
	if err != nil {
		return SysStat{}, err
	}

	const toMB = 1024 * 1024

	var swapTotalMB, swapUsedMB int
	if swapStat, err := mem.SwapMemory(); err == nil {
		swapTotalMB = int(swapStat.Total / toMB)
		swapUsedMB = int(swapStat.Used / toMB)
	}

	var loadAvg1, loadAvg5, loadAvg15 float64
	if loadStat, err := load.Avg(); err == nil {
		loadAvg1 = loadStat.Load1
		loadAvg5 = loadStat.Load5
		loadAvg15 = loadStat.Load15
	}

	netIO := make([]NetIOStat, 0)
	if ioCounters, err := psnet.IOCounters(true); err == nil {
		for _, ioc := range ioCounters {
			if ioc.Name == "lo" {
				continue
			}
			netIO = append(netIO, NetIOStat{
				Name:      ioc.Name,
				BytesRecv: ioc.BytesRecv,
				BytesSent: ioc.BytesSent,
			})
		}
	}

	return SysStat{
		Timestamp:      time.Now(),
		CpuUtilPerCore: cpuPcts,
		MemTotalMB:     int(vmStat.Total / toMB),
		MemUsedMB:      int(vmStat.Used / toMB),
		MemFreeMB:      int(vmStat.Free / toMB),
		SwapTotalMB:    swapTotalMB,
		SwapUsedMB:     swapUsedMB,
		LoadAvg1:       loadAvg1,
		LoadAvg5:       loadAvg5,
		LoadAvg15:      loadAvg15,
		NetIO:          netIO,
	}, nil
}
