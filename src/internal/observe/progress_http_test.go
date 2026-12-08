package observe

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProgressStatusRates(t *testing.T) {
	progItemsTotal.Store(1000)
	progItemsDone.Store(400)
	progBytesTotal.Store(10_000_000_000)
	progBytesDone.Store(4_000_000_000)

	now := time.Now()

	progMu.Lock()
	progSamples = nil

	// 70 minutes of samples at 5 items and 50 MB per minute.
	for m := 70; m >= 0; m-- {
		progSamples = append(progSamples, progSample{
			T:     now.Add(-time.Duration(m) * time.Minute),
			Items: 400 - int64(m)*5,
			Bytes: 4_000_000_000 - int64(m)*50_000_000,
		})
	}
	progMu.Unlock()

	st := progressStatus()
	if len(st.Windows) != 5 {
		t.Fatalf("windows: %d", len(st.Windows))
	}

	for _, w := range st.Windows {
		if !w.Complete || w.ItemsPerMin < 4.9 || w.ItemsPerMin > 5.1 || w.MBPerMin < 49 || w.MBPerMin > 51 {
			t.Fatalf("window %d: %+v", w.Minutes, w)
		}

		if w.RemainingMinItems == nil || *w.RemainingMinItems < 118 || *w.RemainingMinItems > 122 {
			t.Fatalf("remaining items, window %d", w.Minutes)
		}
	}
}

func TestProgressStatusYoungRun(t *testing.T) {
	progMu.Lock()
	progSamples = []progSample{{T: time.Now().Add(-2 * time.Minute)}}
	progMu.Unlock()

	for _, w := range progressStatus().Windows {
		if w.Complete {
			t.Fatalf("window %d claims to be complete for a 2 minute old run", w.Minutes)
		}
	}
}

// TestProgressServer runs only with CORSO_PROGRESS_ADDR set, because the
// server is started from init().
func TestProgressServer(t *testing.T) {
	addr := os.Getenv(ProgressAddrEnv)
	if addr == "" {
		t.Skip("set " + ProgressAddrEnv + " to run")
	}

	time.Sleep(300 * time.Millisecond)

	for _, path := range []string{"/", "/progress/", "/progress/progress.json"} {
		r, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}

		b, _ := io.ReadAll(r.Body)
		r.Body.Close()

		if strings.HasSuffix(path, ".json") != strings.Contains(string(b), `"windows"`) {
			t.Fatalf("%s: %.80s", path, b)
		}
	}
}
