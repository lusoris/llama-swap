package perf

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func nvidiaTestRow(id, count int, stamp time.Time) string {
	return fmt.Sprintf("%d, GPU%d, GPU-%d, 60, 10, %d, 10000, 50, 100, %s, %d", id, id, id, id*9000, stamp.Format(nvidiaTimestampForm), count)
}

func nvidiaTestRounds(t *testing.T, input io.Reader) [][]GpuStat {
	t.Helper()
	ch := make(chan []GpuStat, 10)
	if err := ReadNvidiaSmiRounds(t.Context(), input, 5*time.Second, ch, nil); err != nil {
		t.Fatal(err)
	}
	close(ch)
	var rounds [][]GpuStat
	for round := range ch {
		rounds = append(rounds, round)
	}
	return rounds
}

func TestNvidiaSmiRounds_TwoGPUsOneSnapshot(t *testing.T) {
	later := time.Now().Add(-time.Second).Truncate(time.Millisecond)
	earliest := later.Add(-200 * time.Millisecond)
	rows := nvidiaTestRow(0, 2, later) + "\n" + nvidiaTestRow(1, 2, earliest) + "\n"
	rounds := nvidiaTestRounds(t, strings.NewReader(rows))
	if len(rounds) != 1 || len(rounds[0]) != 2 {
		t.Fatalf("round sizes = %v, want one two-GPU snapshot", rounds)
	}
	if rounds[0][0].ID != 0 || rounds[0][1].ID != 1 {
		t.Fatalf("GPU IDs = %d, %d", rounds[0][0].ID, rounds[0][1].ID)
	}
	for _, stat := range rounds[0] {
		if !stat.Timestamp.Equal(earliest) {
			t.Fatalf("GPU %d sampled at %v, want %v", stat.ID, stat.Timestamp, earliest)
		}
	}
}

func TestNvidiaSmiRounds_EachRoundOneSnapshot(t *testing.T) {
	stamp := time.Now().Add(-time.Second)
	var rows strings.Builder
	for i := range 3 {
		moment := stamp.Add(time.Duration(i) * time.Millisecond)
		fmt.Fprintln(&rows, nvidiaTestRow(0, 2, moment))
		fmt.Fprintln(&rows, nvidiaTestRow(1, 2, moment))
	}
	if got := len(nvidiaTestRounds(t, strings.NewReader(rows.String()))); got != 3 {
		t.Fatalf("rounds = %d, want 3", got)
	}
}

func TestNvidiaSmiRounds_IncompleteAndMalformedDropped(t *testing.T) {
	stamp := time.Now().Add(-time.Second)
	for _, bad := range []string{"", "malformed\n"} {
		rows := nvidiaTestRow(0, 2, stamp) + "\n" + bad
		if bad != "" {
			rows += nvidiaTestRow(1, 2, stamp) + "\n"
		}
		rows += nvidiaTestRow(0, 2, stamp) + "\n" + nvidiaTestRow(1, 2, stamp) + "\n"
		rounds := nvidiaTestRounds(t, strings.NewReader(rows))
		if len(rounds) != 1 || len(rounds[0]) != 2 {
			t.Fatalf("bad=%q: rounds = %v", bad, rounds)
		}
	}
}

func TestNvidiaSmiRounds_CountChange(t *testing.T) {
	stamp := time.Now().Add(-time.Second)
	rows := nvidiaTestRow(0, 2, stamp) + "\n" + nvidiaTestRow(1, 1, stamp) + "\n"
	rounds := nvidiaTestRounds(t, strings.NewReader(rows))
	if len(rounds) != 1 || len(rounds[0]) != 1 || rounds[0][0].ID != 1 {
		t.Fatalf("rounds = %v, want one GPU 1", rounds)
	}
}

func TestNvidiaSmiRounds_RowSplitAcrossReads(t *testing.T) {
	stamp := time.Now().Add(-time.Second)
	rows := nvidiaTestRow(0, 2, stamp) + "\n" + nvidiaTestRow(1, 2, stamp) + "\n"
	input := io.MultiReader(strings.NewReader(rows[:7]), strings.NewReader(rows[7:]))
	rounds := nvidiaTestRounds(t, input)
	if len(rounds) != 1 || len(rounds[0]) != 2 {
		t.Fatalf("rounds = %v, want one two-GPU snapshot", rounds)
	}
}

func TestNvidiaSmiRounds_StaleTimestampDropped(t *testing.T) {
	rows := nvidiaTestRow(0, 1, time.Now().Add(-time.Minute)) + "\n"
	if rounds := nvidiaTestRounds(t, strings.NewReader(rows)); len(rounds) != 0 {
		t.Fatalf("stale rounds = %v", rounds)
	}
}

func TestNvidiaSmiRounds_InvalidTimestampDropped(t *testing.T) {
	stamp := time.Now().Add(time.Minute)
	for _, value := range []string{stamp.Format(nvidiaTimestampForm), "not-a-time"} {
		row := nvidiaTestRow(0, 1, stamp)
		row = strings.Replace(row, stamp.Format(nvidiaTimestampForm), value, 1)
		if rounds := nvidiaTestRounds(t, strings.NewReader(row+"\n")); len(rounds) != 0 {
			t.Fatalf("timestamp %q produced rounds: %v", value, rounds)
		}
	}
}

// One GPU without readable memory must not hide the others: it stays in the
// round with a zero total.
func TestNvidiaSmiRounds_UnreadableMemoryKeepsRound(t *testing.T) {
	stamp := time.Now().Add(-time.Second)
	na := strings.Replace(nvidiaTestRow(0, 2, stamp), " 0, 10000,", " [N/A], [N/A],", 1)
	rounds := nvidiaTestRounds(t, strings.NewReader(na+"\n"+nvidiaTestRow(1, 2, stamp)+"\n"))
	if len(rounds) != 1 || len(rounds[0]) != 2 {
		t.Fatalf("rounds = %v, want one two-GPU snapshot", rounds)
	}
	if got := rounds[0][0].MemTotalMB; got != 0 {
		t.Fatalf("unreadable total = %d, want 0", got)
	}
	if got := rounds[0][1].MemTotalMB; got != 10000 {
		t.Fatalf("readable total = %d, want 10000", got)
	}
}
