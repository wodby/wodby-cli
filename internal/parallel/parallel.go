// Package parallel runs per-service CI work, such as image builds and pushes,
// at the same time while keeping each service's output readable.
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
)

// Limit resolves how many jobs may run at once. A request of zero or less
// means automatic: one job per CPU. The result is at least 1 and never more
// than the number of jobs.
func Limit(requested int, jobs int) int {
	limit := requested
	if limit <= 0 {
		limit = runtime.NumCPU()
	}
	if limit > jobs {
		limit = jobs
	}
	if limit < 1 {
		limit = 1
	}

	return limit
}

// Run calls fn once for each name, with at most limit calls running at a time.
//
// With a limit above 1, every line a job writes to the writers it is given is
// prefixed with the job's name, so interleaved logs stay attributable. With a
// limit of 1 the jobs run one after another and their output passes through
// unchanged.
//
// Once a job fails, no further jobs start; jobs already running finish. Run
// returns the errors of the failed jobs in job order, each labeled with the
// job's name.
func Run(names []string, limit int, stdout io.Writer, stderr io.Writer, fn func(i int, stdout io.Writer, stderr io.Writer) error) error {
	if limit <= 1 {
		for i := range names {
			if err := fn(i, stdout, stderr); err != nil {
				return err
			}
		}
		return nil
	}

	// One lock for both streams keeps a job's line from landing in the middle
	// of another job's line when the two streams share a terminal or log.
	var outputLock sync.Mutex
	width := 0
	for _, name := range names {
		width = max(width, len(name))
	}

	errs := make([]error, len(names))
	var failed atomic.Bool
	slots := make(chan struct{}, limit)
	var jobs sync.WaitGroup

	for i, name := range names {
		slots <- struct{}{}
		if failed.Load() {
			<-slots
			break
		}

		jobs.Add(1)
		go func() {
			defer jobs.Done()
			defer func() { <-slots }()

			prefix := fmt.Sprintf("%-*s | ", width, name)
			jobStdout := newPrefixWriter(stdout, &outputLock, prefix)
			jobStderr := newPrefixWriter(stderr, &outputLock, prefix)

			err := fn(i, jobStdout, jobStderr)
			flushErr := errors.Join(jobStdout.Flush(), jobStderr.Flush())
			if err == nil {
				err = flushErr
			}
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", name, err)
				failed.Store(true)
			}
		}()
	}
	jobs.Wait()

	return errors.Join(errs...)
}

// prefixWriter writes complete lines to dst, each starting with prefix. A
// partial line waits for its newline or for Flush.
type prefixWriter struct {
	dst     io.Writer
	lock    *sync.Mutex
	prefix  string
	pending []byte
}

func newPrefixWriter(dst io.Writer, lock *sync.Mutex, prefix string) *prefixWriter {
	return &prefixWriter{dst: dst, lock: lock, prefix: prefix}
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	w.pending = append(w.pending, p...)

	end := bytes.LastIndexByte(w.pending, '\n')
	if end < 0 {
		return len(p), nil
	}
	if err := w.writeLines(w.pending[:end+1]); err != nil {
		return 0, err
	}
	w.pending = append(w.pending[:0], w.pending[end+1:]...)

	return len(p), nil
}

// Flush writes a trailing partial line, if any, ending it with a newline.
func (w *prefixWriter) Flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	err := w.writeLines(append(w.pending, '\n'))
	w.pending = nil

	return err
}

// writeLines prefixes each newline-terminated line in lines and writes them
// all under the shared lock.
func (w *prefixWriter) writeLines(lines []byte) error {
	var out strings.Builder
	for len(lines) > 0 {
		end := bytes.IndexByte(lines, '\n')
		out.WriteString(w.prefix)
		out.Write(lines[:end+1])
		lines = lines[end+1:]
	}

	w.lock.Lock()
	defer w.lock.Unlock()
	_, err := io.WriteString(w.dst, out.String())

	return err
}
