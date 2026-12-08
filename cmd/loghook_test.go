package cmd

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// overlapWriter records whether two Write calls were ever in flight at once.
type overlapWriter struct {
	inFlight atomic.Int32
	overlap  atomic.Bool
	lines    atomic.Int32
}

func (w *overlapWriter) Write(p []byte) (int, error) {
	if w.inFlight.Add(1) > 1 {
		w.overlap.Store(true)
	}
	time.Sleep(time.Millisecond)
	w.inFlight.Add(-1)
	w.lines.Add(1)
	return len(p), nil
}

func TestLoghookSerializesConcurrentWrites(t *testing.T) {
	w := &overlapWriter{}
	hook := &loghook{Writer: w, Formatter: &log.TextFormatter{DisableTimestamp: true}}
	hook.SetLevel(log.InfoLevel)

	logger := log.New()

	const goroutines = 8
	const perGoroutine = 10

	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perGoroutine {
				assert.NoError(t, hook.Fire(log.NewEntry(logger).WithField("host", i)))
			}
		}()
	}
	wg.Wait()

	require.False(t, w.overlap.Load(), "log hook wrote to its writer from more than one goroutine at a time")
	require.EqualValues(t, goroutines*perGoroutine, w.lines.Load())
}
