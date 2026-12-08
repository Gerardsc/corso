package observe

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWebStatusSnelheid(t *testing.T) {
	webItemsTotaal.Store(1000)
	webItemsKlaar.Store(400)
	webBytesTotaal.Store(10_000_000_000)
	webBytesKlaar.Store(4_000_000_000)

	nu := time.Now()
	webMu.Lock()
	webSamples = nil
	// 70 minuten aan metingen: 5 items en 50 MB per minuut
	for m := 70; m >= 0; m-- {
		webSamples = append(webSamples, webSample{
			T:     nu.Add(-time.Duration(m) * time.Minute),
			Items: 400 - int64(m)*5,
			Bytes: 4_000_000_000 - int64(m)*50_000_000,
		})
	}
	webMu.Unlock()

	st := webStatus()
	if len(st.Vensters) != 5 {
		t.Fatalf("vensters: %d", len(st.Vensters))
	}

	for _, v := range st.Vensters {
		if !v.Volledig || v.ItemsPerMin < 4.9 || v.ItemsPerMin > 5.1 || v.MBPerMin < 49 || v.MBPerMin > 51 {
			t.Fatalf("venster %d: %+v", v.Minuten, v)
		}
		if v.RestMinItem == nil || *v.RestMinItem < 118 || *v.RestMinItem > 122 {
			t.Fatalf("rest items venster %d", v.Minuten)
		}
	}
}

func TestWebServer(t *testing.T) {
	addr := os.Getenv("CORSO_WEB_ADDR")
	if addr == "" {
		t.Skip("alleen met CORSO_WEB_ADDR")
	}

	time.Sleep(300 * time.Millisecond)

	for _, pad := range []string{"/", "/voortgang/", "/voortgang/voortgang.json"} {
		r, err := http.Get("http://" + addr + pad)
		if err != nil {
			t.Fatal(err)
		}

		b, _ := io.ReadAll(r.Body)
		r.Body.Close()

		if strings.HasSuffix(pad, ".json") != strings.Contains(string(b), `"vensters"`) {
			t.Fatalf("%s: %.80s", pad, b)
		}
	}
}
