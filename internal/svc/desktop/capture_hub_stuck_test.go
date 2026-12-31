package desktop

import (
	"os"
	"strings"
	"testing"
	"time"
)

type hubJoin struct {
	r       *os.File
	release func()
	err     error
	took    time.Duration
}

func joinHub(key string, prod hubProducer) chan hubJoin {
	c := make(chan hubJoin, 1)
	go func() {
		t0 := time.Now()
		r, release, err := attachProducer(key, prod, hubTestW, hubTestH, 20, false, hubOut{})
		c <- hubJoin{r, release, err, time.Since(t0)}
	}()
	return c
}

func shortHubWait(t *testing.T, d time.Duration) {
	old := hubFirstWait.get()
	hubFirstWait.set(d)
	t.Cleanup(func() { hubFirstWait.set(old) })
}

// A capture that starts and delivers nothing is replaced by the producer's
// other way to capture, for every reader that waits, and the next capture
// starts with the one that works.
func TestStuckCaptureIsTakenOver(t *testing.T) {
	shortHubWait(t, 2*time.Second)
	var first, second fakeHubProducer
	alt := second.producer("second", true)
	prod := first.producer("first", false)
	prod.alt = &alt
	key := hubProducerKey()
	a := joinHub(key, prod)
	b := joinHub(key, prod)
	src := second.current(t)
	if !first.current(t).stopped.Load() {
		t.Error("the stuck capture still runs beside the other one")
	}
	if _, err := src.w.Write(hubTestFrame(hubTestSize, 9)); err != nil {
		t.Fatal(err)
	}
	var keep []hubJoin
	for _, c := range []chan hubJoin{a, b} {
		j := <-c
		if j.err != nil {
			t.Fatal(j.err)
		}
		keep = append(keep, j)
	}
	for _, j := range keep {
		if got := readHubFrames(t, j.r, hubTestSize, 200*time.Millisecond); len(got) == 0 || got[0][0] != 9 {
			t.Errorf("a reader got %d frames of the other capture", len(got))
		}
	}
	first.mu.Lock()
	n := len(first.sources)
	first.mu.Unlock()
	if n != 1 {
		t.Errorf("the first capture was started %d times", n)
	}
	for _, j := range keep {
		j.release()
		j.r.Close()
	}

	// The next capture of this screen starts with the other way at once.
	for deadline := time.Now().Add(2 * hubLinger); !src.stopped.Load() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	c := joinHub(key, prod)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if second.current(t) != src {
			break
		}
	}
	next := second.current(t)
	if next == src {
		t.Fatal("the next capture did not start with the one that works")
	}
	if _, err := next.w.Write(hubTestFrame(hubTestSize, 5)); err != nil {
		t.Fatal(err)
	}
	j := <-c
	if j.err != nil {
		t.Fatal(j.err)
	}
	j.release()
	j.r.Close()
}

// When nothing delivers, the capture is stopped with the failed start: the
// session's next try gets a new one rather than the stuck one, which used
// to linger.
func TestStuckCaptureIsNotHandedOut(t *testing.T) {
	shortHubWait(t, 300*time.Millisecond)
	var fp fakeHubProducer
	prod := fp.producer("stuck", false)
	key := hubProducerKey()
	j := <-joinHub(key, prod)
	if j.err == nil || !strings.Contains(j.err.Error(), "no picture") {
		t.Fatalf("got %v, want the error about a missing picture", j.err)
	}
	old := fp.current(t)
	if !old.stopped.Load() {
		t.Error("the stuck capture still runs")
	}
	shortHubWait(t, 5*time.Second)
	c := joinHub(key, prod)
	for deadline := time.Now().Add(2 * time.Second); fp.current(t) == old && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if fp.current(t) == old {
		t.Fatal("the next try joined the stuck capture")
	}
	if _, err := fp.current(t).w.Write(hubTestFrame(hubTestSize, 3)); err != nil {
		t.Fatal(err)
	}
	if j = <-c; j.err != nil {
		t.Fatal(j.err)
	}
	j.release()
	j.r.Close()
}
