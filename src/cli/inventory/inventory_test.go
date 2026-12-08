package inventory

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGraph serves a token, a two-level mailbox, a OneDrive with two delta
// pages, and a locked OneDrive for the user "locked".
func fakeGraph(t *testing.T) *httptest.Server {
	t.Helper()

	var srv *httptest.Server

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		folder := func(id string, items, children int, size string) map[string]any {
			return map[string]any{
				"id": id, "totalItemCount": items, "childFolderCount": children,
				"singleValueExtendedProperties": []map[string]string{{"value": size}},
			}
		}

		switch {
		case strings.HasSuffix(p, "/oauth2/v2.0/token"):
			reply(map[string]string{"access_token": "t"})
		case strings.HasSuffix(p, "/mailFolders"):
			reply(map[string]any{"value": []any{folder("inbox", 10, 1, "1000"), folder("sent", 5, 0, "500")}})
		case strings.HasSuffix(p, "/mailFolders/inbox/childFolders"):
			reply(map[string]any{"value": []any{folder("sub", 2, 0, "200")}})
		case strings.Contains(p, "/users/locked/drive"):
			w.WriteHeader(http.StatusLocked)
			reply(map[string]any{"error": map[string]string{
				"code":    "notAllowed",
				"message": "Access to this site has been blocked.",
			}})
		case strings.HasSuffix(p, "/drive/root"):
			reply(map[string]any{"size": 4000})
		case strings.HasSuffix(p, "/drive/root/delta") && r.URL.Query().Get("page") == "":
			reply(map[string]any{
				"value": []any{
					map[string]any{"id": "root", "folder": map[string]any{}},
					map[string]any{"id": "a", "file": map[string]any{}},
				},
				"@odata.nextLink": srv.URL + p + "?page=2",
			})
		case strings.HasSuffix(p, "/drive/root/delta"):
			reply(map[string]any{"value": []any{map[string]any{"id": "b", "file": map[string]any{}}}})
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return srv
}

func TestInventory(t *testing.T) {
	srv := fakeGraph(t)
	defer srv.Close()

	oldGraph, oldLogin := graphBase, loginBase
	graphBase, loginBase = srv.URL+"/v1.0/", srv.URL+"/"

	defer func() { graphBase, loginBase = oldGraph, oldLogin }()

	t.Setenv("AZURE_TENANT_ID", "tenant")
	t.Setenv("AZURE_CLIENT_ID", "client")
	t.Setenv("AZURE_CLIENT_SECRET", "secret")

	out := filepath.Join(t.TempDir(), "inventory.json")

	var table bytes.Buffer

	if err := run(t.Context(), &table, "ok, locked", out); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	var res Result
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}

	got := map[string]User{}
	for _, u := range res.Users {
		got[u.User] = u
	}

	ok := got["ok"]
	if ok.Mailbox.Items != 17 || ok.Mailbox.Bytes != 1700 || ok.Mailbox.Error != "" {
		t.Errorf("mailbox: %+v", ok.Mailbox)
	}

	if ok.OneDrive.Items != 2 || ok.OneDrive.Bytes != 4000 || ok.OneDrive.Error != "" {
		t.Errorf("onedrive: %+v", ok.OneDrive)
	}

	if l := got["locked"].OneDrive; !strings.HasPrefix(l.Error, "423 ") || l.Items != 0 {
		t.Errorf("locked onedrive: %+v", l)
	}

	if !strings.Contains(table.String(), "TOTAL") {
		t.Errorf("table without total:\n%s", table.String())
	}
}

func TestInventoryNeedsUsers(t *testing.T) {
	if err := run(t.Context(), &bytes.Buffer{}, " , ", ""); err == nil {
		t.Fatal("expected an error without users")
	}
}
