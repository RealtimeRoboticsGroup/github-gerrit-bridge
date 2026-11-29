package github

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/trace"
)

func newClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Owner: "o", Repo: "r", Tokens: StaticToken("tok")}
}

func TestDoHeadersAndDecode(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-GitHub-Api-Version") == "" ||
			r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("headers: %v", r.Header)
		}
		if r.URL.Path != "/repos/o/r/pulls/4" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4997")
		w.Header().Set("X-RateLimit-Reset", "1791098302")
		w.Header().Set("X-RateLimit-Resource", "core")
		// Shape captured from the real API (AustinSchuh/bridge-scratch).
		io.WriteString(w, `{"base":{"ref":"layer2"},"head":{"ref":"layer3","sha":"b166"},"node_id":"PR_kw","number":4,
"stack":{"base":{"ref":"main","sha":"fe25"},"id":1725048,"number":6,"position":3,"size":3},"state":"open","extra":1}`)
	})
	pr, err := c.GetPull(context.Background(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 4 || pr.Base.Ref != "layer2" || pr.Stack == nil || pr.Stack.Number != 6 || pr.Stack.Position != 3 {
		t.Errorf("pr = %+v stack %+v", pr, pr.Stack)
	}
	if rl := c.RateLimit(); rl.Remaining != 4997 || rl.Limit != 5000 || rl.Reset.Unix() != 1791098302 {
		t.Errorf("rate = %+v", rl)
	}
}

func TestPagination(t *testing.T) {
	var srvURL string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if r.URL.Query().Get("per_page") != "100" || r.URL.Query().Get("state") != "open" {
			t.Errorf("query %s", r.URL.RawQuery)
		}
		switch page {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls?state=open&per_page=100&page=2>; rel="next", <%s/x?page=3>; rel="last"`, srvURL, srvURL))
			io.WriteString(w, `[{"number":1},{"number":2}]`)
		case "2":
			io.WriteString(w, `[{"number":3}]`)
		}
	})
	srvURL = c.BaseURL
	prs, err := c.ListPulls(context.Background(), "open")
	if err != nil {
		t.Fatal(err)
	}
	var nums []int
	for _, p := range prs {
		nums = append(nums, p.Number)
	}
	if !reflect.DeepEqual(nums, []int{1, 2, 3}) {
		t.Errorf("numbers = %v", nums)
	}
}

func TestAPIErrors(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/404":
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"Not Found"}`)
		case "/repos/o/r/pulls":
			w.WriteHeader(422)
			io.WriteString(w, `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"A pull request already exists"}]}`)
		case "/repos/o/r/pulls/1":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(30*time.Second).Unix()))
			w.WriteHeader(403)
			io.WriteString(w, `{"message":"API rate limit exceeded"}`)
		case "/repos/o/r/pulls/2":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
		}
	})
	ctx := context.Background()
	if _, err := c.GetPull(ctx, 404); !IsNotFound(err) {
		t.Errorf("404: %v", err)
	}
	_, err := c.CreatePull(ctx, NewPull{Title: "t", Head: "h", Base: "b"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 422 || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("422: %v", err)
	}
	_, err = c.GetPull(ctx, 1)
	if !errors.As(err, &ae) || ae.RetryAfter < 20*time.Second || ae.RetryAfter > 31*time.Second {
		t.Errorf("primary rate limit: %v (%v)", err, ae.RetryAfter)
	}
	_, err = c.GetPull(ctx, 2)
	if !errors.As(err, &ae) || ae.RetryAfter != 7*time.Second {
		t.Errorf("secondary rate limit: %v", err)
	}
}

func TestStacks(t *testing.T) {
	var got []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		switch {
		case r.URL.Path == "/repos/o/r/stacks/6/unstack":
			w.WriteHeader(204)
		case r.Method == "POST":
			var in stackPRs
			json.Unmarshal(b, &in)
			var prs []string
			for _, n := range in.PullRequests {
				prs = append(prs, fmt.Sprintf(`{"number":%d,"state":"open","head":{"ref":"l%d"}}`, n, n))
			}
			fmt.Fprintf(w, `{"id":1,"number":7,"base":{"ref":"main"},"open":true,"pull_requests":[%s]}`, strings.Join(prs, ","))
		default:
			io.WriteString(w, `[{"id":1725048,"number":6,"node_id":"PRS_kw","base":{"ref":"main"},"open":true,"created_at":"2026-10-04T05:11:02Z",
"pull_requests":[{"number":1,"state":"open","draft":false,"merged_at":null,"head":{"ref":"layer1","sha":"9d4c"}},
{"number":2,"state":"open","head":{"ref":"layer2","sha":"190a"}}]}]`)
		}
	})
	ctx := context.Background()
	stacks, err := c.ListStacks(ctx)
	if err != nil || len(stacks) != 1 || !reflect.DeepEqual(stacks[0].Numbers(), []int{1, 2}) || stacks[0].Base.Ref != "main" {
		t.Fatalf("ListStacks = %+v, %v", stacks, err)
	}
	s, err := c.CreateStack(ctx, []int{1, 2, 4})
	if err != nil || s.Number != 7 || !reflect.DeepEqual(s.Numbers(), []int{1, 2, 4}) {
		t.Errorf("CreateStack = %+v, %v", s, err)
	}
	if _, err := c.AddToStack(ctx, 7, []int{5}); err != nil {
		t.Error(err)
	}
	if err := c.Unstack(ctx, 6); err != nil {
		t.Error(err)
	}
	want := []string{
		"GET /repos/o/r/stacks ",
		`POST /repos/o/r/stacks {"pull_requests":[1,2,4]}`,
		`POST /repos/o/r/stacks/7/add {"pull_requests":[5]}`,
		"POST /repos/o/r/stacks/6/unstack ",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("requests:\n%q\nwant\n%q", got, want)
	}
}

func TestUpdatePullOmitsUnset(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || string(b) != `{"base":"main"}` {
			t.Errorf("%s %s", r.Method, b)
		}
		io.WriteString(w, `{"number":3}`)
	})
	base := "main"
	if _, err := c.UpdatePull(context.Background(), 3, PullUpdate{Base: &base}); err != nil {
		t.Fatal(err)
	}
}

func TestCommandToken(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	script := filepath.Join(dir, "tok.sh")
	os.WriteFile(script, []byte("#!/bin/sh\necho x >> "+counter+"\necho '  ghp_abc  '\n"), 0o755)
	ct := &CommandToken{Command: []string{script}, TTL: time.Hour}
	for range 3 {
		if tok, err := ct.Token(context.Background()); err != nil || tok != "ghp_abc" {
			t.Fatalf("Token = %q, %v", tok, err)
		}
	}
	ct.Invalidate()
	ct.Token(context.Background())
	b, _ := os.ReadFile(counter)
	if n := strings.Count(string(b), "x"); n != 2 {
		t.Errorf("command ran %d times, want 2 (cache + invalidate)", n)
	}

	bad := &CommandToken{Command: []string{"/bin/sh", "-c", "echo nope >&2; exit 3"}}
	if _, err := bad.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v", err)
	}
}

func TestUnauthorizedInvalidatesToken(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	script := filepath.Join(dir, "tok.sh")
	os.WriteFile(script, []byte("#!/bin/sh\necho x >> "+counter+"\necho t\n"), 0o755)
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"message":"Bad credentials"}`)
	})
	c.Tokens = &CommandToken{Command: []string{script}, TTL: time.Hour}
	c.GetRepo(context.Background())
	c.GetRepo(context.Background())
	b, _ := os.ReadFile(counter)
	if n := strings.Count(string(b), "x"); n != 2 {
		t.Errorf("token fetched %d times, want 2", n)
	}
}

func TestNextLink(t *testing.T) {
	for in, want := range map[string]string{
		``: ``,
		`<https://a/x?page=2>; rel="next", <https://a/x?page=5>; rel="last"`:  `https://a/x?page=2`,
		`<https://a/x?page=1>; rel="prev", <https://a/x?page=1>; rel="first"`: ``,
	} {
		if got := nextLink(in); got != want {
			t.Errorf("nextLink(%q) = %q", in, got)
		}
	}
}

func TestGraphQLAndDraft(t *testing.T) {
	var queries []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		queries = append(queries, in.Query)
		if in.Variables["id"] == "bad" {
			io.WriteString(w, `{"data":null,"errors":[{"message":"Could not resolve to a node"}]}`)
			return
		}
		io.WriteString(w, `{"data":{"x":{"pullRequest":{"isDraft":true}}}}`)
	})
	ctx := context.Background()
	if err := c.SetDraft(ctx, "PR_1", true); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDraft(ctx, "PR_1", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(queries[0], "convertPullRequestToDraft") || !strings.Contains(queries[1], "markPullRequestReadyForReview") {
		t.Errorf("queries = %q", queries)
	}
	var ge *GraphQLError
	if err := c.SetDraft(ctx, "bad", true); !errors.As(err, &ge) || !strings.Contains(err.Error(), "Could not resolve") {
		t.Errorf("err = %v", err)
	}
}

func TestPushes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/brt/fork/activity" || r.URL.Query().Get("ref") != "refs/heads/main" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[
 {"ref":"refs/heads/main","before":"bbb","after":"0000000000000000000000000000000000000000","activity_type":"branch_deletion","actor":{"login":"x","id":3}},
 {"ref":"refs/heads/main","before":"aaa","after":"bbb","activity_type":"force_push","timestamp":"2026-10-20T18:44:12Z","actor":{"login":"maintainer","id":2}},
 {"ref":"refs/heads/other","before":"aaa","after":"ccc","activity_type":"push","actor":{"login":"brt","id":1}},
 {"ref":"refs/heads/main","before":"0000000000000000000000000000000000000000","after":"aaa","activity_type":"branch_creation","actor":{"login":"brt","id":1}}]`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	got, err := c.Pushes(context.Background(), "brt/fork", "refs/heads/main")
	want := []Push{
		{Before: "bbb", After: "0000000000000000000000000000000000000000", Actor: User{Login: "x", ID: 3}},
		{Before: "aaa", After: "bbb", Actor: User{Login: "maintainer", ID: 2}, At: time.Date(2026, 10, 20, 18, 44, 12, 0, time.UTC)},
		{Before: "0000000000000000000000000000000000000000", After: "aaa", Actor: User{Login: "brt", ID: 1}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Pushes = %+v, %v; want %+v", got, err, want)
	}
}

// GETs are revalidated with their ETag: an unchanged answer comes back as
// a 304 (free against the rate limit) and is served from the cache, links
// and all; a changed one replaces it.
func TestETagCache(t *testing.T) {
	version, calls, notModified := "v1", 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		etag := `"` + version + `"`
		if r.Header.Get("If-None-Match") == etag {
			notModified++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Link", `<https://api.github.com/next>; rel="next"`)
		fmt.Fprintf(w, `[{"number":1,"title":%q}]`, version)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	ctx := context.Background()
	get := func() (string, string) {
		var out []PullRequest
		resp, err := c.Do(ctx, http.MethodGet, "/repos/o/r/pulls", nil, &out)
		if err != nil || len(out) != 1 {
			t.Fatalf("get: %v %v", out, err)
		}
		return out[0].Title, resp.Header.Get("Link")
	}
	get()
	if title, link := get(); title != "v1" || notModified != 1 || link == "" {
		t.Errorf("cached: %q link %q, %d not-modified", title, link, notModified)
	}
	version = "v2"
	if title, _ := get(); title != "v2" {
		t.Errorf("changed: %q", title)
	}
	if title, _ := get(); title != "v2" || notModified != 2 || calls != 4 {
		t.Errorf("recached: %q, %d not-modified, %d calls", title, notModified, calls)
	}
}

// fakeLists serves PR 1's REST lists with ETags (bump a version to change
// one) and counts GraphQL queries by kind.
type fakeLists struct {
	version map[string]int // list path suffix -> version
	items   map[string]int // list path suffix -> item count
	noETag  bool
	queries map[string]int
	rest    int // REST requests
	mu      sync.Mutex
}

func (f *fakeLists) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/graphql" {
		b, _ := io.ReadAll(r.Body)
		kind := "edits"
		switch {
		case strings.Contains(string(b), "reviewThreads(first: 100"):
			kind = "threads"
		case strings.Contains(string(b), "reviews(first: 100"):
			kind = "review-edits"
		}
		f.queries[kind]++
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{}}}}`)
		return
	}
	f.rest++
	suffix := strings.TrimPrefix(r.URL.Path, "/repos/o/r/")
	etag := fmt.Sprintf(`"%s-%d"`, suffix, f.version[suffix])
	if !f.noETag {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
	}
	items := make([]string, f.items[suffix])
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":%d}`, i+1)
	}
	fmt.Fprint(w, "["+strings.Join(items, ",")+"]")
}

// GraphQL answers that REST vouches for are reused while every page of
// the lists behind them is unchanged, and asked again the moment one
// changes; thread resolution, which REST cannot see, is always asked
// unless there are no review comments at all.
func TestGraphQLAnswersVouchedByREST(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{"pulls/1/comments": 1}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	now := time.Now()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r", now: func() time.Time { return now }}
	ctx := context.Background()
	call := func() {
		t.Helper()
		now = now.Add(confirmAfter) // answers come confirmAfter apart
		if _, err := c.Edits(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ReviewEdits(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ReviewThreads(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	want := func(edits, reviewEdits, threads int) {
		t.Helper()
		// queryEdits asks twice: issue comments, then review threads.
		if f.queries["edits"] != 2*edits || f.queries["review-edits"] != reviewEdits || f.queries["threads"] != threads {
			t.Errorf("queries = %v, want edits %d, review-edits %d, threads %d", f.queries, edits, reviewEdits, threads)
		}
	}
	// Each answer is asked twice before it is reused: GraphQL can lag.
	call()
	call()
	want(2, 2, 2)
	call() // nothing changed: only the threads are asked again
	want(2, 2, 3)
	f.version["issues/1/comments"]++ // an issue comment edited
	call()
	call()
	want(4, 2, 5)
	f.version["pulls/1/comments"]++ // a review comment edited
	call()
	call()
	want(6, 2, 7)
	f.version["pulls/1/reviews"]++ // a review body edited
	call()
	call()
	want(6, 4, 9)
	f.items["pulls/1/comments"] = 0 // no review comments: no threads
	f.version["pulls/1/comments"]++
	call()
	call()
	call()
	want(8, 4, 9)
}

// The lists behind an answer need not be read again before it if this
// sync read them (WithReads): never another sync's reads, whenever they
// were. They are always read again after it.
func TestVouchedTakesTheSyncsOwnReads(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{"pulls/1/comments": 1}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	sync := WithReads(context.Background())
	for _, ctx := range []context.Context{sync, context.Background()} {
		if _, err := c.ListIssueComments(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ListReviewComments(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	f.rest = 0
	if _, err := c.Edits(sync, 1); err != nil {
		t.Fatal(err)
	}
	if f.rest != 2 {
		t.Errorf("%d REST reads for edits after the sync read the lists: want the 2 after its query", f.rest)
	}
	f.rest = 0
	if _, err := c.ReviewThreads(sync, 1); err != nil {
		t.Fatal(err)
	}
	if f.rest != 0 || f.queries["threads"] != 1 {
		t.Errorf("threads: %d REST reads, %v", f.rest, f.queries)
	}
	// Another sync, or none: read again, though the client read them.
	for _, ctx := range []context.Context{WithReads(context.Background()), context.Background()} {
		f.rest = 0
		if _, err := c.Edits(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if f.rest != 4 {
			t.Errorf("%d REST reads for edits in a sync that read nothing: want 4", f.rest)
		}
	}
	// What the sync read again is what counts.
	f.version["issues/1/comments"]++
	if _, err := c.ListIssueComments(sync, 1); err != nil {
		t.Fatal(err)
	}
	before := f.queries["edits"]
	if _, err := c.Edits(sync, 1); err != nil {
		t.Fatal(err)
	}
	if f.queries["edits"] == before {
		t.Error("edits reused after the comments changed")
	}
}

// Comment sync reads the lists alongside each other, then the answers
// they vouch for alongside each other: those take the pages the lists
// read, and ask REST only for their reads after.
func TestVouchedAlongsideEachOther(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{"pulls/1/comments": 1}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for range 2 {
		ctx := WithReads(context.Background())
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		wg.Go(func() { _, err := c.ListIssueComments(ctx, 1); errs <- err })
		wg.Go(func() { _, err := c.ListReviewComments(ctx, 1); errs <- err })
		wg.Go(func() { _, err := c.ListReviews(ctx, 1); errs <- err })
		wg.Wait()
		f.mu.Lock()
		f.rest = 0
		f.mu.Unlock()
		errs2 := make(chan error, 3)
		wg.Go(func() { _, err := c.Edits(ctx, 1); errs2 <- err })
		wg.Go(func() { _, err := c.ReviewEdits(ctx, 1); errs2 <- err })
		wg.Go(func() { _, err := c.ReviewThreads(ctx, 1); errs2 <- err })
		wg.Wait()
		close(errs)
		close(errs2)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		for err := range errs2 {
			if err != nil {
				t.Fatal(err)
			}
		}
		// Edits reads both comment lists after its query, ReviewEdits
		// the reviews; ReviewThreads reads none.
		if f.rest != 3 {
			t.Errorf("%d REST reads after the lists: want the 3 after the queries", f.rest)
		}
	}
}

// An answer is reused only once it came twice alike for the same lists:
// the first after an edit may be GraphQL not showing it yet (fourth
// audit).
func TestVouchedAnswersConfirmedBeforeReuse(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	lagging := []map[int64]string{{}, {7: "mallory"}}
	computed := 0
	compute := func() (map[int64]string, error) {
		v := lagging[min(computed, len(lagging)-1)]
		computed++
		return v, nil
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	var got map[int64]string
	for range 4 {
		now = now.Add(confirmAfter)
		var err error
		if got, err = c.vouched(context.Background(), "k", []string{c.RepoPath("issues/1/comments")}, compute); err != nil {
			t.Fatal(err)
		}
	}
	if computed != 3 || got[7] != "mallory" {
		t.Errorf("computed %d times, last answer %v", computed, got)
	}
	// Two alike, asked back to back, are not enough: both can lag (fifth
	// audit).
	c.answers, computed = nil, 0
	lagging = []map[int64]string{{}, {}, {7: "mallory"}}
	for range 3 {
		now = now.Add(time.Second)
		got, _ = c.vouched(context.Background(), "k", []string{c.RepoPath("issues/1/comments")}, compute)
	}
	if computed != 3 || got[7] != "mallory" {
		t.Errorf("back to back: computed %d times, last answer %v", computed, got)
	}
	// Counted from when the lists were first seen so, not from the last
	// answer: asked every 20 seconds, the third answer confirms.
	c.answers, computed = nil, 0
	lagging = []map[int64]string{{7: "mallory"}}
	for range 4 {
		now = now.Add(20 * time.Second)
		c.vouched(context.Background(), "k", []string{c.RepoPath("issues/1/comments")}, compute)
	}
	if computed != 3 {
		t.Errorf("every 20s: computed %d times, want 3", computed)
	}
}

// The answers kept are bounded: PRs anyone can open each leave some.
func TestGraphQLAnswersBounded(t *testing.T) {
	defer func(m int) { maxAnswers = m }(maxAnswers)
	maxAnswers = 3
	f := &fakeLists{version: map[string]int{}, items: map[string]int{}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for pr := 1; pr <= 10; pr++ {
		if _, err := c.Edits(context.Background(), pr); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		n := len(c.answers)
		c.mu.Unlock()
		if n > maxAnswers || n == 0 {
			t.Fatalf("%d answers kept", n)
		}
	}
}

// Without ETags, nothing is vouched for.
func TestGraphQLAnswersWithoutETags(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{}, noETag: true, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for range 2 {
		if _, err := c.Edits(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if f.queries["edits"] != 4 {
		t.Errorf("queries = %v", f.queries)
	}
}

// GitHub's ETag covers a page's body, not its Link header: a full last
// page still answers 304 after a next page appears. Lists must still see
// the new items.
func TestETagCacheSeesNewPages(t *testing.T) {
	items := 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		var b strings.Builder
		b.WriteString("[")
		for i := (page-1)*100 + 1; i <= min(page*100, items); i++ {
			if b.Len() > 1 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"id":%d}`, i)
		}
		b.WriteString("]")
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(b.String()))) // body only, as GitHub
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		if page*100 < items {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/issues/1/comments?per_page=100&page=%d>; rel="next"`, "http://"+r.Host, page+1))
		}
		fmt.Fprint(w, b.String())
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	ctx := context.Background()
	if got, err := c.ListIssueComments(ctx, 1); err != nil || len(got) != 100 {
		t.Fatalf("first: %d %v", len(got), err)
	}
	items = 101
	if got, err := c.ListIssueComments(ctx, 1); err != nil || len(got) != 101 {
		t.Errorf("after comment 101: %d %v", len(got), err)
	}
}

func TestETagCacheBoundedByBytes(t *testing.T) {
	big := strings.Repeat("x", maxCachedBody-100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		fmt.Fprintf(w, "%q", big)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for i := range maxCachedBytes/maxCachedBody + 10 {
		if _, err := c.Do(context.Background(), http.MethodGet, fmt.Sprintf("/x/%d", i), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if c.etagBytes > maxCachedBytes || len(c.etags) != len(c.etagOrder) {
		t.Errorf("cache holds %d bytes in %d entries (%d ordered)", c.etagBytes, len(c.etags), len(c.etagOrder))
	}
}

// An answer computed while a list changed under it is not kept: the next
// call asks again.
func TestGraphQLAnswerRacingAChangeIsNotKept(t *testing.T) {
	f := &fakeLists{version: map[string]int{}, items: map[string]int{}, queries: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" && f.queries["edits"] == 0 {
			f.version["issues/1/comments"]++ // an edit lands while GraphQL is asked
		}
		f.handler(w, r)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for range 2 {
		if _, err := c.Edits(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if f.queries["edits"] != 4 { // two queries each time: not reused
		t.Errorf("queries = %v", f.queries)
	}
}

// The token goes to GitHub only: an absolute URL elsewhere (a Link header
// pointing off-site, say) is refused.
func TestDoSendsTheTokenOnlyToGitHub(t *testing.T) {
	got := ""
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer elsewhere.Close()
	c := &Client{BaseURL: "https://api.github.com", Tokens: StaticToken("secret")}
	if _, err := c.Do(context.Background(), http.MethodGet, elsewhere.URL+"/x", nil, nil); err == nil || got != "" {
		t.Errorf("err = %v, token sent: %q", err, got)
	}
	// A relative path is joined to BaseURL as text: one not starting with
	// "/" could name another host.
	for _, p := range []string{"@evil.example/x", "evil.example/x", ".evil.example/x", "?page=2"} {
		if u, err := c.url(p); err == nil {
			t.Errorf("url(%q) = %q", p, u)
		}
	}
	if u, err := c.url("/repos/o/r"); err != nil || u != "https://api.github.com/repos/o/r" {
		t.Errorf("url(/repos/o/r) = %q, %v", u, err)
	}
	if !sameOrigin("https://api.github.com/x?page=2", "https://API.github.com") || sameOrigin("http://api.github.com/x", "https://api.github.com") {
		t.Error("sameOrigin")
	}
}

// A full page of PRs (about 1.7 MB) is revalidated, not fetched in full
// every time.
func TestETagCacheKeepsAPageOfPRs(t *testing.T) {
	if maxCachedBody < 100*17<<10 {
		t.Errorf("a page of 100 PRs (%d bytes) is not cached (bound %d)", 100*17<<10, maxCachedBody)
	}
}

// Dismissals come from a PR's events: what each dismissed review was,
// who dismissed it, saying what, and when, and whether GitHub made it on
// its automatic change of the PR's base (team1868 #210).
func TestDismissals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues/5/events" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"event":"closed","actor":{"login":"x"},"created_at":"2026-10-19T10:00:00Z"},
 {"event":"review_dismissed","actor":{"login":"maint","type":"User"},"created_at":"2026-10-19T11:00:00Z",
  "dismissed_review":{"state":"approved","review_id":70,"dismissal_message":"no"}},
 {"event":"review_dismissed","actor":{"login":"pusher","type":"User"},"created_at":"2026-10-19T12:00:00Z",
  "dismissed_review":{"state":"approved","review_id":71,"dismissal_commit_id":"abc"}},
 {"event":"review_dismissed","actor":{"login":"app[bot]","type":"Bot"},"created_at":"2026-10-19T13:00:00Z",
  "dismissed_review":{"state":"approved","review_id":72}},
 {"event":"automatic_base_change_succeeded","actor":{"login":"merger","type":"User"},"created_at":"2026-10-19T14:00:00Z"},
 {"event":"review_dismissed","actor":{"login":"merger","type":"User"},"created_at":"2026-10-19T14:00:01Z",
  "dismissed_review":{"state":"approved","review_id":73,"dismissal_message":"The base branch was changed."}},
 {"event":"review_dismissed","actor":{"login":"other","type":"User"},"created_at":"2026-10-19T14:00:01Z",
  "dismissed_review":{"state":"approved","review_id":74,"dismissal_message":"The base branch was changed."}},
 {"event":"review_dismissed","actor":{"login":"merger","type":"User"},"created_at":"2026-10-19T14:00:10Z",
  "dismissed_review":{"state":"approved","review_id":75,"dismissal_message":"The base branch was changed."}},
 {"event":"review_dismissed","actor":{"login":"merger","type":"User"},"created_at":"2026-10-19T14:00:00Z",
  "dismissed_review":{"state":"approved","review_id":76,"dismissal_message":"no"}}]`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	ds, err := c.Dismissals(context.Background(), 5)
	want := map[int64]Dismissal{70: {State: "approved", By: "maint", Message: "no", At: time.Date(2026, 10, 19, 11, 0, 0, 0, time.UTC)},
		71: {State: "approved", By: "pusher", Commit: "abc", At: time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)},
		72: {State: "approved", By: "app[bot]", Bot: true, At: time.Date(2026, 10, 19, 13, 0, 0, 0, time.UTC)},
		// GitHub's own, on its automatic base change, as the merger: only
		// with its message, by that actor, within the same moment.
		73: {State: "approved", By: "merger", Message: BaseChanged, Retarget: true, At: time.Date(2026, 10, 19, 14, 0, 1, 0, time.UTC)},
		74: {State: "approved", By: "other", Message: BaseChanged, At: time.Date(2026, 10, 19, 14, 0, 1, 0, time.UTC)},
		75: {State: "approved", By: "merger", Message: BaseChanged, At: time.Date(2026, 10, 19, 14, 0, 10, 0, time.UTC)},
		76: {State: "approved", By: "merger", Message: "no", At: time.Date(2026, 10, 19, 14, 0, 0, 0, time.UTC)}}
	if err != nil || !reflect.DeepEqual(ds, want) {
		t.Errorf("dismissals %+v, err %v", ds, err)
	}
}

// A write is noted in the run's trace once GitHub takes it: not a read,
// not a GraphQL query (a POST that reads), not a refused write.
func TestWritesAreTraced(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/issues/9/comments" {
			http.Error(w, `{"message":"no"}`, http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/graphql":
			io.WriteString(w, `{"data":{}}`)
		default:
			io.WriteString(w, `{}`)
		}
	})
	tr := trace.New()
	ctx := trace.With(context.Background(), tr)
	if _, err := c.GetPull(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if err := c.GraphQL(ctx, "query { viewer { login } }", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIssueComment(ctx, 9, "x"); err == nil {
		t.Fatal("refused comment: no error")
	}
	if w, n := tr.Writes(); n != 0 {
		t.Fatalf("reads and a refused write traced as writes: %q", w)
	}
	if _, err := c.CreateIssueComment(ctx, 4, "x"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDraft(ctx, "PR_1", true); err != nil {
		t.Fatal(err)
	}
	w, n := tr.Writes()
	if n != 2 || w[0] != "github POST /repos/o/r/issues/4/comments" || w[1] != "github graphql convertPullRequestToDraft" {
		t.Errorf("writes %q", w)
	}
}

// The merge settings, as GitHub's repository API names them.
func TestRepoMergeSettings(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"full_name":"o/r","allow_squash_merge":true,"allow_merge_commit":false,"allow_rebase_merge":true,`+
			`"squash_merge_commit_message":"PR_BODY","merge_commit_message":"PR_TITLE"}`)
	})
	r, err := c.GetRepo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.AllowSquashMerge == nil || !*r.AllowSquashMerge || r.AllowMergeCommit == nil || *r.AllowMergeCommit ||
		r.AllowRebaseMerge == nil || !*r.AllowRebaseMerge || r.SquashMergeCommitMessage != "PR_BODY" || r.MergeCommitMessage != "PR_TITLE" {
		t.Errorf("got %+v", r)
	}
}

// Who may push: write or admin (maintain reads as write), for the
// account asked about, not whoever has its login now.
func TestCanPush(t *testing.T) {
	perms := map[string]string{"writer": "write", "admin": "admin", "reader": "read", "nobody": "none", "renamed": "write"}
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		login := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/collaborators/"), "/permission")
		p, ok := perms[login]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		id := 1
		if login == "renamed" {
			id = 2 // someone else took the login
		}
		fmt.Fprintf(w, `{"permission":%q,"user":{"login":%q,"id":%d}}`, p, login, id)
	})
	for login, want := range map[string]bool{"writer": true, "admin": true, "reader": false, "nobody": false, "renamed": false, "ghost": false} {
		got, err := c.CanPush(context.Background(), User{Login: login, ID: 1})
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", login, got, err, want)
		}
	}
	// No account id on either side matches nothing.
	anon := newClient(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"permission":"write"}`) })
	if got, err := anon.CanPush(context.Background(), User{Login: "writer"}); got || err != nil {
		t.Errorf("no ids: %v %v", got, err)
	}
	bad := newClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	if _, err := bad.CanPush(context.Background(), User{Login: "writer", ID: 1}); err == nil {
		t.Error("a failure is not an error")
	}
}

// A commit's check runs, every attempt, as GitHub lists them.
func TestCheckRuns(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/commits/abc/check-runs" || r.URL.Query().Get("filter") != "all" {
			t.Errorf("asked %s", r.URL)
		}
		io.WriteString(w, `{"total_count":1,"check_runs":[{"id":3,"name":"build","status":"completed","conclusion":"failure",`+
			`"html_url":"h","details_url":"d","started_at":"2026-11-20T10:00:00Z","completed_at":"2026-11-20T10:05:00Z",`+
			`"output":{"title":"2 tests failed","summary":"see the log"},"app":{"name":"GitHub Actions"}}]}`)
	})
	runs, err := c.CheckRuns(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Name != "build" || runs[0].Conclusion != "failure" || runs[0].Output.Title != "2 tests failed" ||
		runs[0].App.Name != "GitHub Actions" || runs[0].CompletedAt == nil || runs[0].HTMLURL != "h" {
		t.Errorf("got %+v", runs)
	}
}

// A merge names its method, message and the head it is for; a PR's
// commits come with their parents.
func TestMergePullAndCommits(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/pulls/7/merge":
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if in["merge_method"] != "squash" || in["sha"] != "abc" || in["commit_title"] != "T (#7)" || in["commit_message"] != "M\n\nChange-Id: I1" {
				t.Errorf("merge body %v", in)
			}
			io.WriteString(w, `{"sha":"def","merged":true}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/commits":
			io.WriteString(w, `[{"sha":"a","parents":[{"sha":"p"}]},{"sha":"b","parents":[{"sha":"a"},{"sha":"s"}]}]`)
		default:
			t.Errorf("asked %s %s", r.Method, r.URL)
		}
	})
	sha, err := c.MergePull(context.Background(), 7, MergeInput{Title: "T (#7)", Message: "M\n\nChange-Id: I1", SHA: "abc", Method: "squash"})
	if err != nil || sha != "def" {
		t.Errorf("merge: %q %v", sha, err)
	}
	commits, err := c.PullCommits(context.Background(), 7)
	if err != nil || len(commits) != 2 || len(commits[1].Parents) != 2 || commits[1].Parents[1].SHA != "s" {
		t.Errorf("commits: %+v %v", commits, err)
	}
}

// A stacked PR is merged with merge-async, directly and without bypassing
// rules, and its result polled for: the commit it made, or GitHub's own
// reason it failed.
func TestMergePullStacked(t *testing.T) {
	asyncMergePoll, asyncMergeTries = time.Millisecond, 5
	t.Cleanup(func() { asyncMergePoll, asyncMergeTries = 2*time.Second, 30 })
	for _, tc := range []struct {
		final, sha, err string
		first           string // the merge's own answer, if not pending on u-1
	}{
		{`{"status":"merged","details":{"sha":"def"}}`, "def", "", ""},
		{`{"status":"failed","details":{"message":"At least 1 approving review is required."}}`, "", "At least 1 approving review is required.", ""},
		{`{"status":"enqueued","details":{}}`, "", "did not merge it directly", ""},
		{`{"status":"merged","details":{}}`, "", "did not say as which commit", ""},
		{`{"status":"pending","details":{"uuid":"u-1"}}`, "", "still merging", ""}, // never done
		{`{"status":"pending","details":{}}`, "", "still merging", ""},             // its uuid kept
		{"", "", "still merging", `{"status":"pending","details":{}}`},             // nothing to poll for
	} {
		// How many times it asks: until done, at most asyncMergeTries.
		wantPolls := map[string]int{`{"status":"pending","details":{"uuid":"u-1"}}`: asyncMergeTries, `{"status":"pending","details":{}}`: asyncMergeTries, "": 0}[tc.final]
		if _, ok := map[string]bool{`{"status":"pending","details":{"uuid":"u-1"}}`: true, `{"status":"pending","details":{}}`: true, "": true}[tc.final]; !ok {
			wantPolls = 3
		}
		polls := 0
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				io.WriteString(w, `{"number":7,"head":{"sha":"abc"},"base":{"ref":"main"},"stack":{"position":1,"size":2}}`)
			case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/pulls/7/merge-async":
				var in map[string]any
				json.NewDecoder(r.Body).Decode(&in)
				if in["merge_method"] != "squash" || in["sha"] != "abc" || in["merge_action"] != "direct_merge" || in["bypass_rules"] != nil || in["Stacked"] != nil {
					t.Errorf("merge body %v", in)
				}
				w.WriteHeader(http.StatusAccepted)
				io.WriteString(w, cmp.Or(tc.first, `{"status":"pending","details":{"uuid":"u-1"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/merge-async/u-1":
				if polls++; polls < 3 {
					io.WriteString(w, `{"status":"pending","details":{"uuid":"u-1"}}`)
					return
				}
				io.WriteString(w, tc.final)
			default:
				t.Errorf("asked %s %s", r.Method, r.URL)
			}
		})
		sha, err := c.MergePull(context.Background(), 7, MergeInput{Message: "M", SHA: "abc", Method: "squash", Stacked: true, Base: "main"})
		var ae *APIError
		// GitHub's refusals are for the user: a status under 500, which
		// /submit's reply quotes.
		if sha != tc.sha || (tc.err == "") != (err == nil) || (err != nil && (!errors.As(err, &ae) || !strings.Contains(ae.Message, tc.err) || ae.Status >= 500)) {
			t.Errorf("%s: %q %v", tc.final, sha, err)
		}
		if polls != wantPolls {
			t.Errorf("%s: %d polls, want %d", tc.final, polls, wantPolls)
		}
	}
	// GitHub refusing it (409: another merge of it pending) is its answer,
	// for the user; the re-read failing merges nothing.
	for _, tc := range []struct {
		pull, merge int
		user        bool
	}{{http.StatusOK, http.StatusConflict, true}, {http.StatusInternalServerError, 0, false}} {
		merged := false
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				w.WriteHeader(tc.pull)
				io.WriteString(w, `{"number":7,"head":{"sha":"abc"},"base":{"ref":"main"},"stack":{"position":1,"size":2}}`)
			case r.Method == http.MethodPut:
				merged = true
				w.WriteHeader(tc.merge)
				io.WriteString(w, `{"message":"A merge of this pull request is already pending."}`)
			default:
				t.Errorf("asked %s %s", r.Method, r.URL)
			}
		})
		_, err := c.MergePull(context.Background(), 7, MergeInput{SHA: "abc", Method: "squash", Stacked: true, Base: "main"})
		var ae *APIError
		if err == nil || merged != (tc.merge != 0) || (tc.user && (!errors.As(err, &ae) || ae.Status >= 500 || !strings.Contains(ae.Message, "already pending"))) {
			t.Errorf("%+v: merged %v, %v", tc, merged, err)
		}
	}
}

// Read again before the merge, a stacked PR must still be the stack's
// bottom, on the branch, at the head that was seen: GitHub merges the PRs
// below it too, and its sha guards only this one's head.
func TestMergePullStackedChanged(t *testing.T) {
	for _, pr := range []string{
		`{"head":{"sha":"new"},"base":{"ref":"main"},"stack":{"position":1}}`,
		`{"head":{"sha":"abc"},"base":{"ref":"other"},"stack":{"position":1}}`,
		`{"head":{"sha":"abc"},"base":{"ref":"main"},"stack":{"number":3,"position":2}}`,
	} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7" {
				io.WriteString(w, pr)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/stacks/3" {
				// The PR below it is open: it is not the bottom.
				io.WriteString(w, `{"number":3,"pull_requests":[{"number":6,"state":"open"},{"number":7,"state":"open"}]}`)
				return
			}
			t.Errorf("%s: asked %s %s", pr, r.Method, r.URL)
		})
		_, err := c.MergePull(context.Background(), 7, MergeInput{SHA: "abc", Method: "squash", Stacked: true, Base: "main"})
		var ae *APIError
		if !errors.As(err, &ae) || !strings.Contains(ae.Message, "changed") {
			t.Errorf("%s: %v", pr, err)
		}
	}
	// Nothing to compare the base with: refused too.
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"head":{"sha":"abc"},"base":{"ref":""}}`)
			return
		}
		t.Errorf("asked %s %s", r.Method, r.URL)
	})
	if _, err := c.MergePull(context.Background(), 7, MergeInput{SHA: "abc", Method: "squash", Stacked: true}); err == nil {
		t.Error("merged with no base to check")
	}
}

// GitHub keeps a stack's merged PRs at its bottom: the PR above them, at
// position 2, is the bottom now, and merges (team1868 #200).
func TestMergePullStackedAboveAMergedBottom(t *testing.T) {
	merged := false
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			io.WriteString(w, `{"number":7,"head":{"sha":"abc"},"base":{"ref":"main"},"stack":{"number":3,"position":2,"size":3}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/stacks/3":
			io.WriteString(w, `{"number":3,"pull_requests":[{"number":6,"state":"closed","merged_at":"2026-11-28T02:46:42Z"},{"number":7,"state":"open"},{"number":8,"state":"open"}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/pulls/7/merge-async":
			merged = true
			io.WriteString(w, `{"status":"merged","details":{"sha":"def"}}`)
		default:
			t.Errorf("asked %s %s", r.Method, r.URL)
		}
	})
	sha, err := c.MergePull(context.Background(), 7, MergeInput{SHA: "abc", Method: "squash", Stacked: true, Base: "main"})
	if !merged || sha != "def" || err != nil {
		t.Errorf("merged %v: %q %v", merged, sha, err)
	}
}

// GetPull's commit count, which /submit's 250-commit guard reads.
func TestGetPullCommits(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"number":7,"commits":300}`)
	})
	pr, err := c.GetPull(context.Background(), 7)
	if err != nil || pr.Commits != 300 {
		t.Errorf("%+v %v", pr, err)
	}
}

// Seventeenth review (mutation testing): BranchProtected had no test, so the
// importer's and applyOne's refusals rested on nothing.
func TestBranchProtected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/branches/classic":
			fmt.Fprint(w, `{"protected":true}`)
		case "/repos/o/r/branches/ruled", "/repos/o/r/branches/plain":
			fmt.Fprint(w, `{"protected":false}`)
		case "/repos/o/r/rules/branches/ruled", "/repos/o/r/rules/branches/new":
			fmt.Fprint(w, `[{"type":"pull_request"}]`)
		case "/repos/o/r/rules/branches/plain", "/repos/o/r/rules/branches/classic":
			fmt.Fprint(w, `[]`)
		case "/repos/o/r/branches/denied", "/repos/o/r/rules/branches/rulesdenied":
			http.Error(w, `{"message":"no"}`, http.StatusForbidden)
		case "/repos/o/r/branches/rulesdenied":
			fmt.Fprint(w, `{"protected":false}`)
		default:
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	for _, tc := range []struct {
		branch      string
		want, isErr bool
	}{
		{"classic", true, false},     // classic protection
		{"ruled", true, false},       // a ruleset's rule
		{"new", true, false},         // not yet a branch, but a ruleset covers it
		{"plain", false, false},      // neither
		{"gone", false, false},       // no branch, no rules (404s)
		{"denied", false, true},      // cannot read the branch
		{"rulesdenied", false, true}, // cannot read its rules
	} {
		got, err := c.BranchProtected(context.Background(), tc.branch)
		if got != tc.want || (err != nil) != tc.isErr {
			t.Errorf("BranchProtected(%s) = %v, %v; want %v, error %v", tc.branch, got, err, tc.want, tc.isErr)
		}
	}
}

// Seventeenth review: a failed read of a thread's comments past its first 100 is
// an error, not an answer that leaves their edits out.
func TestEditsErrsWhenTheRestOfAThreadCannotBeRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			fmt.Fprint(w, "[]")
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), "node(id:"):
			http.Error(w, `{"message":"no"}`, http.StatusForbidden)
		case strings.Contains(string(b), "reviewThreads("):
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"T1","comments":{"pageInfo":{"hasNextPage":true,"endCursor":"c100"},"nodes":[]}}]}}}}}`)
		default:
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: StaticToken("t"), Owner: "o", Repo: "r"}
	if edits, err := c.Edits(context.Background(), 1); err == nil {
		t.Errorf("Edits = %v, nil; want an error", edits)
	}
}

// Review requests go to the PR's requested_reviewers, by login; an
// account is read by id; a PR says who it asks.
func TestReviewRequests(t *testing.T) {
	var got []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		switch r.URL.Path {
		case "/user/77":
			io.WriteString(w, `{"login":"mike-gh","id":77,"type":"User"}`)
		case "/repos/o/r/pulls/3":
			io.WriteString(w, `{"number":3,"requested_reviewers":[{"login":"jane-gh","id":78,"type":"User"}]}`)
		default:
			io.WriteString(w, `{}`)
		}
	})
	ctx := context.Background()
	if err := c.RequestReviewers(ctx, 3, []string{"mike-gh"}); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveRequestedReviewers(ctx, 3, []string{"mike-gh"}); err != nil {
		t.Fatal(err)
	}
	u, err := c.UserByID(ctx, 77)
	if err != nil || u != (User{Login: "mike-gh", ID: 77, Type: "User"}) {
		t.Errorf("UserByID: %+v %v", u, err)
	}
	pr, err := c.GetPull(ctx, 3)
	if err != nil || len(pr.RequestedReviewers) != 1 || pr.RequestedReviewers[0].ID != 78 {
		t.Errorf("GetPull: %+v %v", pr, err)
	}
	want := []string{
		`POST /repos/o/r/pulls/3/requested_reviewers {"reviewers":["mike-gh"]}`,
		`DELETE /repos/o/r/pulls/3/requested_reviewers {"reviewers":["mike-gh"]}`,
		`GET /user/77 `,
		`GET /repos/o/r/pulls/3 `,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("requests:\n%q\nwant\n%q", got, want)
	}
}
