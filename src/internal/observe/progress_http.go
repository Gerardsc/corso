package observe

// Live progress over HTTP.
//
// Set CORSO_PROGRESS_ADDR (for example "127.0.0.1:8080" or ":8080") and corso
// serves a small progress page at "/" and machine-readable JSON at any path
// ending in "progress.json". Both show items and bytes done against the total
// known so far, plus the throughput over the last 1, 5, 10, 30 and 60 minutes
// with an estimated time remaining per window.
//
// Totals grow while collections are enumerated: Exchange contributes the item
// count of every folder, OneDrive the file count and file sizes. Exchange does
// not know message sizes up front, so an Exchange run has no byte total, only a
// byte rate.
//
// The server is opt-in, unauthenticated and read-only. It exposes counts and the
// command line's positional arguments and resource owners, never item content.
// Bind it to loopback or put it behind an authenticating proxy when the address
// is reachable by others.

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProgressAddrEnv names the environment variable that enables the HTTP progress page.
const ProgressAddrEnv = "CORSO_PROGRESS_ADDR"

var (
	progItemsTotal atomic.Int64
	progItemsDone  atomic.Int64
	progBytesTotal atomic.Int64
	progBytesDone  atomic.Int64
	progStart      = time.Now()

	progMu      sync.Mutex
	progSamples []progSample // one sample per progInterval, roughly an hour kept
)

const (
	progInterval   = 10 * time.Second
	progMaxSamples = 61*6 + 1
)

type progSample struct {
	T     time.Time
	Items int64
	Bytes int64
}

// AddExpected registers items (and their bytes, when known) that still have to
// be processed. Negative values remove previously registered work.
func AddExpected(items, bytes int64) {
	progItemsTotal.Add(items)
	progBytesTotal.Add(bytes)
}

// AddBytesDone counts bytes that were processed outside of an ItemProgress reader.
func AddBytesDone(n int64) { progBytesDone.Add(n) }

// itemDone is called for every item a progress channel reports (see listen).
func itemDone() { progItemsDone.Add(1) }

// countingReader counts the bytes read through it.
type countingReader struct {
	r interface {
		Read([]byte) (int, error)
		Close() error
	}
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		progBytesDone.Add(int64(n))
	}

	return n, err
}

func (c *countingReader) Close() error { return c.r.Close() }

func init() {
	addr := os.Getenv(ProgressAddrEnv)
	if addr == "" {
		return
	}

	go progSampler()

	// Only the end of the path matters, so the page also works behind a
	// path-based reverse proxy route such as /progress/.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "progress.json") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(progressStatus())

			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(progressPage))
	})

	go func() { _ = http.ListenAndServe(addr, h) }()
}

func progSampler() {
	for {
		s := progSample{T: time.Now(), Items: progItemsDone.Load(), Bytes: progBytesDone.Load()}

		progMu.Lock()
		progSamples = append(progSamples, s)

		if len(progSamples) > progMaxSamples {
			progSamples = progSamples[len(progSamples)-progMaxSamples:]
		}
		progMu.Unlock()

		time.Sleep(progInterval)
	}
}

// ProgressWindow is the throughput over the last Minutes minutes.
type ProgressWindow struct {
	Minutes int `json:"minutes"`
	// Complete is false while the run is younger than the window.
	Complete          bool     `json:"complete"`
	ItemsPerMin       float64  `json:"items_per_min"`
	MBPerMin          float64  `json:"mb_per_min"`
	RemainingMinItems *float64 `json:"remaining_min_items,omitempty"`
	RemainingMinBytes *float64 `json:"remaining_min_bytes,omitempty"`
}

// ProgressStatus is the JSON document served at progress.json.
type ProgressStatus struct {
	Task       string           `json:"task"`
	Start      time.Time        `json:"start"`
	Now        time.Time        `json:"now"`
	ItemsDone  int64            `json:"items_done"`
	ItemsTotal int64            `json:"items_total"`
	BytesDone  int64            `json:"bytes_done"`
	BytesTotal int64            `json:"bytes_total"`
	Windows    []ProgressWindow `json:"windows"`
}

// progressTask describes the running command: positional arguments plus the
// values of the resource owner flags. Other flag values are left out.
func progressTask() string {
	a := os.Args[1:]
	keep := []string{}

	for i := 0; i < len(a); i++ {
		if strings.HasPrefix(a[i], "--") {
			switch a[i] {
			case "--user", "--mailbox", "--site", "--group":
				if i+1 < len(a) {
					keep = append(keep, a[i+1])
					i++
				}
			}

			continue
		}

		keep = append(keep, a[i])
	}

	return strings.Join(keep, " ")
}

func progressStatus() ProgressStatus {
	now := time.Now()
	st := ProgressStatus{
		Task:       progressTask(),
		Start:      progStart,
		Now:        now,
		ItemsDone:  progItemsDone.Load(),
		ItemsTotal: progItemsTotal.Load(),
		BytesDone:  progBytesDone.Load(),
		BytesTotal: progBytesTotal.Load(),
	}

	progMu.Lock()
	samples := append([]progSample(nil), progSamples...)
	progMu.Unlock()

	for _, m := range []int{1, 5, 10, 30, 60} {
		w := ProgressWindow{Minutes: m}
		limit := now.Add(-time.Duration(m) * time.Minute)

		var base *progSample

		for i := range samples {
			if !samples[i].T.Before(limit) {
				base = &samples[i]

				if i > 0 {
					base = &samples[i-1]
					w.Complete = true
				}

				break
			}
		}

		if base == nil || now.Sub(base.T) < 5*time.Second {
			st.Windows = append(st.Windows, w)
			continue
		}

		mins := now.Sub(base.T).Minutes()
		w.ItemsPerMin = float64(st.ItemsDone-base.Items) / mins
		w.MBPerMin = float64(st.BytesDone-base.Bytes) / 1e6 / mins

		if w.ItemsPerMin > 0 && st.ItemsTotal > st.ItemsDone {
			r := float64(st.ItemsTotal-st.ItemsDone) / w.ItemsPerMin
			w.RemainingMinItems = &r
		}

		if w.MBPerMin > 0 && st.BytesTotal > st.BytesDone {
			r := float64(st.BytesTotal-st.BytesDone) / 1e6 / w.MBPerMin
			w.RemainingMinBytes = &r
		}

		st.Windows = append(st.Windows, w)
	}

	return st
}

//go:embed progress.html
var progressPage string
