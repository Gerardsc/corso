// Package inventory adds `corso inventory`: before a backup, report per user
// how large the mailbox and the OneDrive are and how many items they hold.
//
//	corso inventory --users a@example.com,b@example.com [--json inventory.json]
//
// It reads the same app registration as a backup (AZURE_TENANT_ID,
// AZURE_CLIENT_ID, AZURE_CLIENT_SECRET) and needs no permission a backup does
// not already have:
//   - mailbox: every folder, hidden ones included; item count from
//     totalItemCount and size from the folder's PR_MESSAGE_SIZE_EXTENDED
//     (0x0E08) extended property
//   - OneDrive: size from drive/root, file count from one delta pass
//
// When Graph refuses a user (for example an unlicensed mailbox or a locked
// OneDrive) the reason is reported next to that user and the others continue.
package inventory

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

// Endpoints, variables so tests can point them at a local server.
var (
	graphBase = "https://graph.microsoft.com/v1.0/"
	loginBase = "https://login.microsoftonline.com/"
)

// maxParallel bounds the users inventoried at once, to stay friendly to Graph throttling.
const maxParallel = 4

// Part is the size of one service for one user.
type Part struct {
	Items int64  `json:"items"`
	Bytes int64  `json:"bytes"`
	Error string `json:"error,omitempty"`
}

// User is the inventory of one user.
type User struct {
	User     string `json:"user"`
	Mailbox  Part   `json:"mailbox"`
	OneDrive Part   `json:"onedrive"`
}

// Result is the whole inventory, as written by --json.
type Result struct {
	Time  time.Time `json:"time"`
	Users []User    `json:"users"`
}

// AddCommands attaches the inventory command to the root command.
func AddCommands(parent *cobra.Command) {
	var users, out string

	c := &cobra.Command{
		Use:   "inventory",
		Short: "Report mailbox and OneDrive size and item counts per user, before a backup",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), cmd.OutOrStdout(), users, out)
		},
	}
	c.Flags().StringVar(&users, "users", "", "comma-separated users (UPN or ID)")
	c.Flags().StringVar(&out, "json", "", "also write the result as JSON to this file")
	parent.AddCommand(c)
}

type graph struct {
	hc    *http.Client
	token string
}

func newGraph(ctx context.Context) (*graph, error) {
	tenant, client, secret := os.Getenv("AZURE_TENANT_ID"), os.Getenv("AZURE_CLIENT_ID"), os.Getenv("AZURE_CLIENT_SECRET")
	if tenant == "" || client == "" || secret == "" {
		return nil, fmt.Errorf("AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET must be set")
	}

	g := &graph{hc: &http.Client{Timeout: 2 * time.Minute}}
	body := url.Values{
		"client_id":     {client},
		"client_secret": {secret},
		"grant_type":    {"client_credentials"},
		"scope":         {"https://graph.microsoft.com/.default"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		loginBase+url.PathEscape(tenant)+"/oauth2/v2.0/token", strings.NewReader(body.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var tok struct {
		AccessToken string `json:"access_token"`
		Description string `json:"error_description"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("getting a token: %v %s", err, tok.Description)
	}

	g.token = tok.AccessToken

	return g, nil
}

// get fetches one Graph page into v, waiting out 429 and 503 responses.
func (g *graph) get(ctx context.Context, u string, v any) error {
	if !strings.HasPrefix(u, "http") {
		u = graphBase + u
	}

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}

		req.Header.Set("Authorization", "Bearer "+g.token)

		resp, err := g.hc.Do(req)
		if err != nil {
			if attempt < 3 {
				time.Sleep(5 * time.Second)
				continue
			}

			return err
		}

		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		throttled := resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusServiceUnavailable

		if throttled && attempt < 8 {
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if wait <= 0 {
				wait = 10
			}

			time.Sleep(time.Duration(wait) * time.Second)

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

const folderQuery = "?includeHiddenFolders=true&$top=100&$select=totalItemCount,childFolderCount" +
	"&$expand=singleValueExtendedProperties($filter=id%20eq%20'Long%200x0E08')"

func (g *graph) mailbox(ctx context.Context, user string) Part {
	var p Part

	stack := []string{"users/" + url.PathEscape(user) + "/mailFolders" + folderQuery}

	for len(stack) > 0 {
		page := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		var r struct {
			Value []struct {
				ID       string `json:"id"`
				Items    int64  `json:"totalItemCount"`
				Children int64  `json:"childFolderCount"`
				Props    []struct {
					Value string `json:"value"`
				} `json:"singleValueExtendedProperties"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}

		if err := g.get(ctx, page, &r); err != nil {
			p.Error = err.Error()
			return p
		}

		for _, f := range r.Value {
			p.Items += f.Items

			if len(f.Props) > 0 {
				n, _ := strconv.ParseInt(f.Props[0].Value, 10, 64)
				p.Bytes += n
			}

			if f.Children > 0 {
				stack = append(stack,
					"users/"+url.PathEscape(user)+"/mailFolders/"+url.PathEscape(f.ID)+"/childFolders"+folderQuery)
			}
		}

		if r.Next != "" {
			stack = append(stack, r.Next)
		}
	}

	return p
}

func (g *graph) oneDrive(ctx context.Context, user string) Part {
	var p Part

	var root struct {
		Size int64 `json:"size"`
	}

	if err := g.get(ctx, "users/"+url.PathEscape(user)+"/drive/root?$select=size", &root); err != nil {
		p.Error = err.Error()
		return p
	}

	p.Bytes = root.Size

	page := "users/" + url.PathEscape(user) + "/drive/root/delta?$select=id,file&$top=999"

	for page != "" {
		var r struct {
			Value []struct {
				File *struct{} `json:"file"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}

		if err := g.get(ctx, page, &r); err != nil {
			p.Error = "file count incomplete: " + err.Error()
			return p
		}

		for _, x := range r.Value {
			if x.File != nil {
				p.Items++
			}
		}

		page = r.Next
	}

	return p
}

func run(ctx context.Context, w io.Writer, users, out string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	var list []string

	for _, u := range strings.Split(users, ",") {
		if u = strings.TrimSpace(u); u != "" {
			list = append(list, u)
		}
	}

	if len(list) == 0 {
		return fmt.Errorf("--users is required")
	}

	g, err := newGraph(ctx)
	if err != nil {
		return err
	}

	res := Result{Time: time.Now().UTC(), Users: make([]User, len(list))}
	sem := make(chan struct{}, maxParallel)

	var wg sync.WaitGroup

	for i, u := range list {
		wg.Add(1)

		go func(i int, u string) {
			defer wg.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			res.Users[i] = User{User: u, Mailbox: g.mailbox(ctx, u), OneDrive: g.oneDrive(ctx, u)}
		}(i, u)
	}

	wg.Wait()

	sort.SliceStable(res.Users, func(a, b int) bool {
		return res.Users[a].Mailbox.Bytes+res.Users[a].OneDrive.Bytes >
			res.Users[b].Mailbox.Bytes+res.Users[b].OneDrive.Bytes
	})

	writeTable(w, res)

	if out != "" {
		b, err := json.Marshal(res)
		if err != nil {
			return err
		}

		return os.WriteFile(out, b, 0o600)
	}

	return nil
}

func writeTable(w io.Writer, res Result) {
	var mail, drive Part

	fmt.Fprintf(w, "%-34s %12s %10s %12s %10s\n", "user", "mailbox", "items", "onedrive", "files")

	for _, u := range res.Users {
		fmt.Fprintf(w, "%-34s %12s %10d %12s %10d %s\n", u.User, gb(u.Mailbox.Bytes), u.Mailbox.Items,
			gb(u.OneDrive.Bytes), u.OneDrive.Items, strings.TrimSpace(u.Mailbox.Error+" "+u.OneDrive.Error))

		mail.Bytes += u.Mailbox.Bytes
		mail.Items += u.Mailbox.Items
		drive.Bytes += u.OneDrive.Bytes
		drive.Items += u.OneDrive.Items
	}

	fmt.Fprintf(w, "%-34s %12s %10d %12s %10d\n", "TOTAL", gb(mail.Bytes), mail.Items, gb(drive.Bytes), drive.Items)
}

func gb(b int64) string {
	return strconv.FormatFloat(float64(b)/1e9, 'f', 1, 64) + " GB"
}
