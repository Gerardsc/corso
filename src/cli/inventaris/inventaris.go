// Package inventaris (fork-uitbreiding, 2026-12-08): vóór de backup per account opvragen
// hoe groot de mailbox en de OneDrive zijn, en hoeveel items ze bevatten.
//
//	corso inventaris --users a@x,b@y [--json /werk/inventaris.json]
//
// Gebruikt dezelfde app-registratie als de backup (AZURE_TENANT_ID, AZURE_CLIENT_ID,
// AZURE_CLIENT_SECRET) en alleen leesrechten die de backup al heeft:
//   - mailbox: alle mappen (ook verborgen), aantal items + mapgrootte (MAPI-eigenschap 0x0E08)
//   - OneDrive: grootte uit drive/root, aantal bestanden via één delta-doorloop (999 per pagina)
//
// Werkt Microsoft niet mee (bv. een geblokkeerde OneDrive), dan staat de reden erbij.
// De uitvoer is een tabel plus één regel "INVENTARIS-JSON {...}" voor de statuspagina.
package inventaris

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
)

type Onderdeel struct {
	Items int64  `json:"items"`
	Bytes int64  `json:"bytes"`
	Fout  string `json:"fout,omitempty"`
}

type Account struct {
	Account  string    `json:"account"`
	Mailbox  Onderdeel `json:"mailbox"`
	OneDrive Onderdeel `json:"onedrive"`
}

type Uitkomst struct {
	Tijd     time.Time `json:"tijd"`
	Accounts []Account `json:"accounts"`
}

func AddCommands(parent *cobra.Command) {
	var users, uit string

	c := &cobra.Command{
		Use:   "inventaris",
		Short: "Grootte en aantal items van mailbox en OneDrive per account (vóór de backup)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), cmd.OutOrStdout(), users, uit)
		},
	}
	c.Flags().StringVar(&users, "users", "", "accounts, komma-gescheiden")
	c.Flags().StringVar(&uit, "json", "", "schrijf de uitkomst ook naar dit bestand")
	parent.AddCommand(c)
}

type graph struct {
	hc    *http.Client
	token string
}

func newGraph(ctx context.Context) (*graph, error) {
	t, c, s := os.Getenv("AZURE_TENANT_ID"), os.Getenv("AZURE_CLIENT_ID"), os.Getenv("AZURE_CLIENT_SECRET")
	if t == "" || c == "" || s == "" {
		return nil, fmt.Errorf("AZURE_TENANT_ID/AZURE_CLIENT_ID/AZURE_CLIENT_SECRET ontbreken")
	}

	g := &graph{hc: &http.Client{Timeout: 2 * time.Minute}}
	body := url.Values{
		"client_id": {c}, "client_secret": {s}, "grant_type": {"client_credentials"},
		"scope": {"https://graph.microsoft.com/.default"},
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://login.microsoftonline.com/"+url.PathEscape(t)+"/oauth2/v2.0/token", strings.NewReader(body.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("token ophalen mislukt: %v %s", err, tok.Error)
	}

	g.token = tok.AccessToken

	return g, nil
}

// get haalt een Graph-pagina op; bij 429/503 wordt gewacht (Retry-After) en opnieuw geprobeerd.
func (g *graph) get(ctx context.Context, u string, v any) error {
	if !strings.HasPrefix(u, "https://") {
		u = "https://graph.microsoft.com/v1.0/" + u
	}

	for poging := 0; ; poging++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Authorization", "Bearer "+g.token)

		resp, err := g.hc.Do(req)
		if err != nil {
			if poging < 3 {
				time.Sleep(5 * time.Second)
				continue
			}

			return err
		}

		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		afgeremd := resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusServiceUnavailable

		if afgeremd && poging < 8 {
			w, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if w <= 0 {
				w = 10
			}

			time.Sleep(time.Duration(w) * time.Second)

			continue
		}

		if resp.StatusCode != http.StatusOK {
			var e struct {
				Error struct{ Code, Message string }
			}
			_ = json.Unmarshal(b, &e)

			return fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(e.Error.Message))
		}

		return json.Unmarshal(b, v)
	}
}

const mapVelden = "?includeHiddenFolders=true&$top=100&$select=totalItemCount,childFolderCount" +
	"&$expand=singleValueExtendedProperties($filter=id%20eq%20'Long%200x0E08')"

func (g *graph) mailbox(ctx context.Context, u string) Onderdeel {
	var o Onderdeel

	stapel := []string{"users/" + url.PathEscape(u) + "/mailFolders" + mapVelden}
	for len(stapel) > 0 {
		pg := stapel[len(stapel)-1]
		stapel = stapel[:len(stapel)-1]

		var r struct {
			Value []struct {
				ID         string                   `json:"id"`
				Items      int64                    `json:"totalItemCount"`
				Kinderen   int64                    `json:"childFolderCount"`
				Eigenschap []struct{ Value string } `json:"singleValueExtendedProperties"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}

		if err := g.get(ctx, pg, &r); err != nil {
			o.Fout = err.Error()
			return o
		}

		for _, f := range r.Value {
			o.Items += f.Items
			if len(f.Eigenschap) > 0 {
				n, _ := strconv.ParseInt(f.Eigenschap[0].Value, 10, 64)
				o.Bytes += n
			}

			if f.Kinderen > 0 {
				stapel = append(stapel, "users/"+url.PathEscape(u)+"/mailFolders/"+url.PathEscape(f.ID)+"/childFolders"+mapVelden)
			}
		}

		if r.Next != "" {
			stapel = append(stapel, r.Next)
		}
	}

	return o
}

func (g *graph) onedrive(ctx context.Context, u string) Onderdeel {
	var o Onderdeel

	var root struct {
		Size int64 `json:"size"`
	}
	if err := g.get(ctx, "users/"+url.PathEscape(u)+"/drive/root?$select=size", &root); err != nil {
		o.Fout = err.Error()
		return o
	}

	o.Bytes = root.Size

	pg := "users/" + url.PathEscape(u) + "/drive/root/delta?$select=id,file&$top=999"
	for pg != "" {
		var r struct {
			Value []struct {
				File *struct{} `json:"file"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}

		if err := g.get(ctx, pg, &r); err != nil {
			o.Fout = "telling onvolledig: " + err.Error()
			return o
		}

		for _, x := range r.Value {
			if x.File != nil {
				o.Items++
			}
		}

		pg = r.Next
	}

	return o
}

func run(ctx context.Context, w io.Writer, users, uit string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	var lijst []string

	for _, u := range strings.Split(users, ",") {
		if u = strings.TrimSpace(u); u != "" {
			lijst = append(lijst, u)
		}
	}

	if len(lijst) == 0 {
		return fmt.Errorf("geef --users")
	}

	g, err := newGraph(ctx)
	if err != nil {
		return err
	}

	res := Uitkomst{Tijd: time.Now().UTC(), Accounts: make([]Account, len(lijst))}
	sem := make(chan struct{}, 4) // max 4 accounts tegelijk: vriendelijk voor Microsoft-throttling

	var wg sync.WaitGroup

	for i, u := range lijst {
		wg.Add(1)

		go func(i int, u string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			res.Accounts[i] = Account{Account: u, Mailbox: g.mailbox(ctx, u), OneDrive: g.onedrive(ctx, u)}
		}(i, u)
	}

	wg.Wait()

	sort.SliceStable(res.Accounts, func(a, b int) bool {
		return res.Accounts[a].Mailbox.Bytes+res.Accounts[a].OneDrive.Bytes >
			res.Accounts[b].Mailbox.Bytes+res.Accounts[b].OneDrive.Bytes
	})

	var tm, to Onderdeel

	fmt.Fprintf(w, "%-34s %12s %10s %12s %10s\n", "account", "mail", "items", "onedrive", "bestanden")

	for _, a := range res.Accounts {
		fmt.Fprintf(w, "%-34s %12s %10d %12s %10d %s\n", a.Account, gb(a.Mailbox.Bytes), a.Mailbox.Items,
			gb(a.OneDrive.Bytes), a.OneDrive.Items, strings.TrimSpace(a.Mailbox.Fout+" "+a.OneDrive.Fout))
		tm.Bytes += a.Mailbox.Bytes
		tm.Items += a.Mailbox.Items
		to.Bytes += a.OneDrive.Bytes
		to.Items += a.OneDrive.Items
	}

	fmt.Fprintf(w, "%-34s %12s %10d %12s %10d\n", "TOTAAL", gb(tm.Bytes), tm.Items, gb(to.Bytes), to.Items)

	j, _ := json.Marshal(res)
	fmt.Fprintf(w, "INVENTARIS-JSON %s\n", j)

	if uit != "" {
		return os.WriteFile(uit, j, 0o644)
	}

	return nil
}

func gb(b int64) string {
	return strconv.FormatFloat(float64(b)/1e9, 'f', 1, 64) + " GB"
}
