package observe

// Webvoortgang (fork-uitbreiding, 2026-12-08).
// Zet CORSO_WEB_ADDR (bv. ":8080") en corso start een kleine webserver met een
// voortgangspagina (/) en JSON (/voortgang.json). Getoond worden: items en bytes
// klaar vs. totaal, en de snelheid over de laatste 1, 5, 10, 30 en 60 minuten,
// met de verwachte resttijd per venster.
//
// Totalen ontstaan tijdens het inventariseren (Exchange: aantal berichten per map,
// OneDrive: aantal bestanden + bestandsgrootte). Exchange kent vooraf geen
// berichtgrootte, dus bij Exchange is er geen MB-totaal, wel een MB-snelheid.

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

var (
	webItemsTotaal atomic.Int64
	webItemsKlaar  atomic.Int64
	webBytesTotaal atomic.Int64
	webBytesKlaar  atomic.Int64
	webStart       = time.Now()

	webMu      sync.Mutex
	webSamples []webSample // één meting per 10 s, max 61 minuten
)

const webInterval = 10 * time.Second

type webSample struct {
	T     time.Time
	Items int64
	Bytes int64
}

// AddExpected meldt items (en, indien bekend, bytes) die nog geback-upt moeten worden.
func AddExpected(items, bytes int64) {
	webItemsTotaal.Add(items)
	webBytesTotaal.Add(bytes)
}

// itemDone wordt aangeroepen voor elk verwerkt item (zie listen()).
func itemDone() { webItemsKlaar.Add(1) }

// countingReader telt gelezen bytes (de daadwerkelijke upload naar kopia).
type countingReader struct {
	r interface {
		Read([]byte) (int, error)
		Close() error
	}
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		webBytesKlaar.Add(int64(n))
	}

	return n, err
}

func (c *countingReader) Close() error { return c.r.Close() }

// AddBytesDone telt bytes die buiten een reader om verwerkt zijn (Exchange).
func AddBytesDone(n int64) { webBytesKlaar.Add(n) }

func init() {
	addr := os.Getenv("CORSO_WEB_ADDR")
	if addr == "" {
		return
	}

	go webSampler()

	// werkt ook achter een route met pad (bv. /voortgang/): alleen het einde van het pad telt
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "voortgang.json") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(webStatus())

			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(webPagina))
	})

	go func() { _ = http.ListenAndServe(addr, h) }()
}

func webSampler() {
	for {
		s := webSample{T: time.Now(), Items: webItemsKlaar.Load(), Bytes: webBytesKlaar.Load()}

		webMu.Lock()
		webSamples = append(webSamples, s)
		if len(webSamples) > 61*6+1 {
			webSamples = webSamples[len(webSamples)-(61*6+1):]
		}
		webMu.Unlock()

		time.Sleep(webInterval)
	}
}

type webVenster struct {
	Minuten     int      `json:"minuten"`
	Volledig    bool     `json:"volledig"` // false = loopt nog korter dan het venster
	ItemsPerMin float64  `json:"items_per_min"`
	MBPerMin    float64  `json:"mb_per_min"`
	RestMinItem *float64 `json:"rest_min_items,omitempty"`
	RestMinMB   *float64 `json:"rest_min_mb,omitempty"`
}

type webStatusT struct {
	Taak        string       `json:"taak"`
	Start       time.Time    `json:"start"`
	Nu          time.Time    `json:"nu"`
	ItemsKlaar  int64        `json:"items_klaar"`
	ItemsTotaal int64        `json:"items_totaal"`
	BytesKlaar  int64        `json:"bytes_klaar"`
	BytesTotaal int64        `json:"bytes_totaal"`
	Vensters    []webVenster `json:"vensters"`
}

func webTaak() string {
	a := os.Args[1:]
	keep := []string{}

	for i := 0; i < len(a); i++ {
		if strings.HasPrefix(a[i], "--") {
			if a[i] == "--user" || a[i] == "--mailbox" || a[i] == "--site" || a[i] == "--group" {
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

func webStatus() webStatusT {
	now := time.Now()
	st := webStatusT{
		Taak:        webTaak(),
		Start:       webStart,
		Nu:          now,
		ItemsKlaar:  webItemsKlaar.Load(),
		ItemsTotaal: webItemsTotaal.Load(),
		BytesKlaar:  webBytesKlaar.Load(),
		BytesTotaal: webBytesTotaal.Load(),
	}

	webMu.Lock()
	samples := append([]webSample(nil), webSamples...)
	webMu.Unlock()

	for _, m := range []int{1, 5, 10, 30, 60} {
		v := webVenster{Minuten: m}
		grens := now.Add(-time.Duration(m) * time.Minute)
		var oud *webSample

		for i := range samples {
			if !samples[i].T.Before(grens) {
				oud = &samples[i]
				if i > 0 {
					oud = &samples[i-1]
					v.Volledig = true
				}

				break
			}
		}

		if oud == nil || now.Sub(oud.T) < 5*time.Second {
			st.Vensters = append(st.Vensters, v)
			continue
		}

		min := now.Sub(oud.T).Minutes()
		v.ItemsPerMin = float64(st.ItemsKlaar-oud.Items) / min
		v.MBPerMin = float64(st.BytesKlaar-oud.Bytes) / 1e6 / min

		if v.ItemsPerMin > 0 && st.ItemsTotaal > st.ItemsKlaar {
			r := float64(st.ItemsTotaal-st.ItemsKlaar) / v.ItemsPerMin
			v.RestMinItem = &r
		}

		if v.MBPerMin > 0 && st.BytesTotaal > st.BytesKlaar {
			r := float64(st.BytesTotaal-st.BytesKlaar) / 1e6 / v.MBPerMin
			v.RestMinMB = &r
		}

		st.Vensters = append(st.Vensters, v)
	}

	return st
}

//go:embed web.html
var webPagina string
