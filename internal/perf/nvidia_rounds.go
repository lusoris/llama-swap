package perf

import (
	"bufio"
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
)

const (
	nvidiaMaxGPUs       = 256
	nvidiaClockSlack    = 2 * time.Second
	nvidiaTimestampForm = "2006/01/02 15:04:05.000"
	nvidiaQueryFields   = "--query-gpu=index,name,uuid,temperature.gpu,utilization.gpu,memory.used,memory.total,fan.speed,power.draw,timestamp,count"
)

type nvidiaRound struct {
	stats    []GpuStat
	seen     map[int]bool
	count    int
	first    time.Time
	earliest time.Time
	bad      bool
}

// parseNvidiaRoundRow parses one row of the nvidiaQueryFields query. A GPU
// whose memory is unreadable (unified memory reports N/A) stays in the round
// with a zero total: monitoring still shows it and placement leaves it out.
func parseNvidiaRoundRow(line string) (GpuStat, time.Time, int, bool) {
	fields := strings.Split(line, ",")
	if len(fields) != 11 {
		return GpuStat{}, time.Time{}, 0, false
	}
	stamp, err := time.ParseInLocation(nvidiaTimestampForm, strings.TrimSpace(fields[9]), time.Local)
	if err != nil {
		return GpuStat{}, time.Time{}, 0, false
	}
	count, err := strconv.Atoi(strings.TrimSpace(fields[10]))
	if err != nil || count < 1 || count > nvidiaMaxGPUs {
		return GpuStat{}, time.Time{}, 0, false
	}
	id, err := strconv.Atoi(strings.TrimSpace(fields[0]))
	if err != nil || id < 0 {
		return GpuStat{}, time.Time{}, 0, false
	}
	stat := ParseNvidiaSmiLine(line)
	if stat == nil {
		return GpuStat{}, time.Time{}, 0, false
	}
	stat.Timestamp = stamp
	return *stat, stamp, count, true
}

func (r *nvidiaRound) reset(count int, stamp time.Time) {
	r.stats = make([]GpuStat, 0, count)
	r.seen = make(map[int]bool, count)
	r.count, r.first, r.earliest, r.bad = count, stamp, stamp, false
}

func (r *nvidiaRound) add(stat GpuStat, stamp time.Time) {
	if r.seen[stat.ID] {
		r.bad = true
		return
	}
	r.seen[stat.ID] = true
	r.stats = append(r.stats, stat)
	if stamp.Before(r.earliest) {
		r.earliest = stamp
	}
}

func (r *nvidiaRound) startsNew(id, count int, stamp time.Time, interval time.Duration) bool {
	return r.count == 0 || count != r.count || r.seen[id] || stamp.Sub(r.first) >= interval || r.first.Sub(stamp) >= interval
}

func (r *nvidiaRound) valid(arrival time.Time, interval time.Duration) bool {
	return !r.bad && !r.earliest.After(arrival) && arrival.Sub(r.earliest) <= interval+nvidiaClockSlack
}

func (r *nvidiaRound) publish(ch chan<- []GpuStat) {
	for i := range r.stats {
		r.stats[i].Timestamp = r.earliest
	}
	select {
	case ch <- r.stats:
	default:
	}
}

// nvidiaRounds groups nvidia-smi rows into rounds and publishes each full one.
type nvidiaRounds struct {
	round    nvidiaRound
	interval time.Duration
	ch       chan<- []GpuStat
	logger   *logmon.Monitor
	wasBad   bool
}

func (n *nvidiaRounds) row(line string) {
	stat, stamp, count, ok := parseNvidiaRoundRow(line)
	if !ok {
		n.round.bad = true
		logNvidiaRoundState(n.logger, &n.wasBad, true)
		return
	}
	if n.round.startsNew(stat.ID, count, stamp, n.interval) {
		n.begin(count, stamp)
	}
	n.round.add(stat, stamp)
	if len(n.round.stats) == n.round.count {
		n.finish()
	}
}

// begin drops an unfinished round and opens the next one. A malformed row seen
// before any good one belongs to the round being opened.
func (n *nvidiaRounds) begin(count int, stamp time.Time) {
	carryBad := n.round.count == 0 && n.round.bad
	if n.round.count > 0 {
		logNvidiaRoundState(n.logger, &n.wasBad, true)
	}
	n.round.reset(count, stamp)
	n.round.bad = carryBad
}

func (n *nvidiaRounds) finish() {
	bad := !n.round.valid(time.Now(), n.interval)
	logNvidiaRoundState(n.logger, &n.wasBad, bad)
	if !bad {
		n.round.publish(n.ch)
	}
	n.round = nvidiaRound{}
}

// ReadNvidiaSmiRounds publishes only full, fresh GPU rounds. The caller owns
// the reader's deadline or cancellation (the nvidia-smi child is context bound).
func ReadNvidiaSmiRounds(ctx context.Context, input io.Reader, interval time.Duration, ch chan<- []GpuStat, logger *logmon.Monitor) error {
	scanner := bufio.NewScanner(input)
	rounds := nvidiaRounds{interval: interval, ch: ch, logger: logger}
	for scanner.Scan() && ctx.Err() == nil {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			rounds.row(line)
		}
	}
	return scanner.Err()
}

func logNvidiaRoundState(logger *logmon.Monitor, wasBad *bool, bad bool) {
	if *wasBad == bad {
		return
	}
	*wasBad = bad
	if logger == nil {
		return
	}
	if bad {
		logger.Warn("nvidia-smi: dropped an incomplete or invalid GPU round")
	} else {
		logger.Info("nvidia-smi: GPU rounds valid again")
	}
}
