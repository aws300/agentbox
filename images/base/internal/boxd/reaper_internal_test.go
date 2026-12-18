package boxd

import (
	"errors"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestReaperNeverTakesAnOwnChild holds boxd's own children as zombies on
// purpose, in both windows in which a reaper could take them, while the
// reaper runs without a pause, and checks every exit status.
//
//   - Window 1: between the fork and the entry in the table. The start
//     function sleeps after the fork; the child has ended by then. Only
//     the spawn lock keeps the reaper away (rule 1 in reaper.go).
//   - Window 2: between the child's end and Wait. Only the table keeps the
//     reaper away (rule 2).
//
// (TestMain of the external tests has made this process a subreaper.)
func TestReaperNeverTakesAnOwnChild(t *testing.T) {
	t.Parallel()

	stop := make(chan struct{})

	var hammer sync.WaitGroup

	hammer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				reapOrphans()
			}
		}
	})

	const (
		workers = 8
		rounds  = 40
	)

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		fails []string
	)

	for w := range workers {
		wg.Go(func() {
			for r := range rounds {
				code := 1 + (w*rounds+r)%100
				// It leaves an orphan too, so the reaper has work.
				cmd := exec.Command("/bin/sh", "-c", "( ( : ) & ) ; exit "+strconv.Itoa(code))

				err := startChild(cmd, func() error {
					serr := cmd.Start()

					time.Sleep(25 * time.Millisecond) // window 1: a zombie not yet in the table

					return serr
				})
				if err != nil {
					mu.Lock()
					fails = append(fails, "start: "+err.Error())
					mu.Unlock()

					continue
				}

				time.Sleep(5 * time.Millisecond) // window 2: a zombie in the table

				reapOrphans()

				err = waitChild(cmd)

				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != code {
					mu.Lock()
					fails = append(fails, "exit "+strconv.Itoa(code)+": "+errString(err))
					mu.Unlock()
				}
			}
		})
	}

	wg.Wait()
	close(stop)
	hammer.Wait()

	if len(fails) > 0 {
		t.Fatalf("%d of %d statuses lost; first: %s", len(fails), workers*rounds, fails[0])
	}

	children.mu.Lock()
	left := len(children.pids)
	children.mu.Unlock()

	// Other tests run beside this one; only a leak would keep growing.
	if left > 1000 {
		t.Fatalf("%d pids left in the table", left)
	}
}

func errString(err error) string {
	if err == nil {
		return "no error"
	}

	return err.Error()
}
