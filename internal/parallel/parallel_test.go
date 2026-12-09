package parallel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLimit(t *testing.T) {
	cpus := runtime.NumCPU()
	tests := []struct {
		name      string
		requested int
		jobs      int
		want      int
	}{
		{name: "automatic is capped by jobs", requested: 0, jobs: 1, want: 1},
		{name: "automatic uses CPUs", requested: 0, jobs: cpus + 5, want: cpus},
		{name: "negative is automatic", requested: -1, jobs: cpus + 5, want: cpus},
		{name: "explicit is capped by jobs", requested: 8, jobs: 3, want: 3},
		{name: "explicit serial", requested: 1, jobs: 3, want: 1},
		{name: "no jobs still allows one", requested: 4, jobs: 0, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Limit(tt.requested, tt.jobs); got != tt.want {
				t.Fatalf("Limit(%d, %d) = %d, want %d", tt.requested, tt.jobs, got, tt.want)
			}
		})
	}
}

func TestRunSerialPassesOutputThrough(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var order []int

	err := Run([]string{"php", "nginx"}, 1, &stdout, &stderr, func(i int, out io.Writer, errOut io.Writer) error {
		order = append(order, i)
		fmt.Fprintf(out, "out %d\n", i)
		fmt.Fprintf(errOut, "err %d", i)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(order) != "[0 1]" {
		t.Fatalf("order = %v", order)
	}
	if stdout.String() != "out 0\nout 1\n" || stderr.String() != "err 0err 1" {
		t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestRunSerialStopsAtFirstError(t *testing.T) {
	calls := 0
	err := Run([]string{"php", "nginx"}, 1, io.Discard, io.Discard, func(i int, _ io.Writer, _ io.Writer) error {
		calls++
		return errors.New("boom")
	})
	if err == nil || err.Error() != "boom" || calls != 1 {
		t.Fatalf("err %v, calls %d", err, calls)
	}
}

func TestRunPrefixesWholeLines(t *testing.T) {
	var stdout, stderr syncBuffer
	names := []string{"php", "nginx"}

	err := Run(names, 2, &stdout, &stderr, func(i int, out io.Writer, errOut io.Writer) error {
		for n := 0; n < 200; n++ {
			// Split writes must still come out as one prefixed line.
			fmt.Fprintf(out, "%s line ", names[i])
			fmt.Fprintf(out, "%d\n", n)
		}
		fmt.Fprint(errOut, "no trailing newline")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	counts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "php   | php line "):
			counts["php"]++
		case strings.HasPrefix(line, "nginx | nginx line "):
			counts["nginx"]++
		default:
			t.Fatalf("unexpected line %q", line)
		}
	}
	if counts["php"] != 200 || counts["nginx"] != 200 {
		t.Fatalf("line counts %v", counts)
	}

	errLines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	if len(errLines) != 2 {
		t.Fatalf("stderr %q", stderr.String())
	}
	for _, line := range errLines {
		if line != "php   | no trailing newline" && line != "nginx | no trailing newline" {
			t.Fatalf("unexpected stderr line %q", line)
		}
	}
}

func TestRunRespectsLimit(t *testing.T) {
	var running, peak atomic.Int32
	names := []string{"a", "b", "c", "d", "e", "f"}

	err := Run(names, 2, io.Discard, io.Discard, func(int, io.Writer, io.Writer) error {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		running.Add(-1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 2 {
		t.Fatalf("peak concurrency %d, want 2", peak.Load())
	}
}

func TestRunWaitsForRunningJobsAfterFailure(t *testing.T) {
	names := []string{"php", "nginx", "node", "solr"}
	var started sync.Map
	phpFailed := make(chan struct{})
	var nginxFinished atomic.Bool

	err := Run(names, 2, io.Discard, io.Discard, func(i int, _ io.Writer, _ io.Writer) error {
		started.Store(names[i], true)
		switch names[i] {
		case "php":
			defer close(phpFailed)
			return errors.New("build failed")
		case "nginx":
			<-phpFailed
			// Give Run a chance to start another job if it wrongly would.
			time.Sleep(20 * time.Millisecond)
			nginxFinished.Store(true)
			return errors.New("push failed")
		}
		return nil
	})

	if !nginxFinished.Load() {
		t.Fatal("Run returned before the running job finished")
	}
	for _, name := range []string{"node", "solr"} {
		if _, ok := started.Load(name); ok {
			t.Fatalf("%s started after a job failed", name)
		}
	}
	if err == nil || err.Error() != "php: build failed\nnginx: push failed" {
		t.Fatalf("err = %v", err)
	}
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes Run makes when
// it flushes jobs from different goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
