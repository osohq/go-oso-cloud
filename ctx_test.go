package oso

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const ctxTestApiKey = "e_0123456789_12345_osotesttoken01xiIn"

var (
	ctxTestActor    = NewValue("User", "alice")
	ctxTestResource = NewValue("Repo", "acme")
)

// newCountingServer returns a server that counts requests and serves them with handler.
// Cleanup unblocks any handler still waiting on release before closing the server.
func newCountingServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, release <-chan struct{})) (*httptest.Server, *int32) {
	var hits int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		handler(w, r, release)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv, &hits
}

func hangUntilClientGone(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
	// The server only notices a client disconnect once the request body has been read.
	io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
	case <-release:
	}
}

// failsOnceThenAllows answers the first request with status and Retry-After, and later ones with success.
func failsOnceThenAllows(status int, retryAfter string) func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
	var calls int32
	return func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(status)
			w.Write([]byte(`{"message":"try again later"}`))
			return
		}
		w.Write([]byte(`{"allowed":true,"results":["1"],"next_page_token":null}`))
	}
}

// hostRecorder records the host of every request the SDK hands to its transport,
// including requests a ctx-aware transport would refuse to send.
type hostRecorder struct {
	mu         sync.Mutex
	hosts      []string
	idleCloses int32
}

func (h *hostRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.hosts = append(h.hosts, r.URL.Host)
	h.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (h *hostRecorder) CloseIdleConnections() {
	atomic.AddInt32(&h.idleCloses, 1)
}

func (h *hostRecorder) count(rawURL string) int {
	u, _ := url.Parse(rawURL)
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, host := range h.hosts {
		if host == u.Host {
			n++
		}
	}
	return n
}

// cancelOnRetry is a retry-client logger that cancels ctx when the client starts backing off.
type cancelOnRetry struct{ cancel context.CancelFunc }

func (l cancelOnRetry) Debug(msg string, _ ...interface{}) {
	if msg == "retrying request" {
		l.cancel()
	}
}
func (cancelOnRetry) Info(string, ...interface{})  {}
func (cancelOnRetry) Warn(string, ...interface{})  {}
func (cancelOnRetry) Error(string, ...interface{}) {}

func TestCtxAlreadyCancelledSendsNoRequest(t *testing.T) {
	srv, hits := newCountingServer(t, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		w.Write([]byte(`{"allowed":true}`))
	})
	rec := &hostRecorder{}
	o := NewClientWithOptions(srv.URL, ctxTestApiKey, ClientOptions{FallbackUrl: srv.URL, HttpClient: &http.Client{Transport: rec}})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err := o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected an immediate return, took %v", elapsed)
	}
	if n := rec.count(srv.URL); n != 0 {
		t.Errorf("expected no request to be handed to the transport, got %d", n)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("expected no requests to reach the server, got %d", n)
	}
	if n := atomic.LoadInt32(&rec.idleCloses); n != 0 {
		t.Errorf("expected the idle connection pool to be left alone, it was closed %d times", n)
	}
}

func TestCtxDeadlineBoundsSlowServer(t *testing.T) {
	srv, hits := newCountingServer(t, hangUntilClientGone)
	// A per-attempt timeout longer than the caller's deadline, with retries enabled.
	o := NewClientWithOptions(srv.URL, ctxTestApiKey, ClientOptions{HttpClient: &http.Client{Timeout: 2 * time.Second}})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > time.Second {
		t.Errorf("expected to return at about the 200ms deadline, took %v", elapsed)
	}
	if n := atomic.LoadInt32(hits); n > 1 {
		t.Errorf("expected no retries after the deadline, server saw %d attempts", n)
	}
}

func TestCtxCancelDuringRetryBackoff(t *testing.T) {
	// go-retryablehttp honors Retry-After on 503, so the client would back off for 10s.
	srv, hits := newCountingServer(t, failsOnceThenAllows(http.StatusServiceUnavailable, "10"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := NewClientWithOptions(srv.URL, ctxTestApiKey, ClientOptions{Logger: cancelOnRetry{cancel}})

	start := time.Now()
	_, err := o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("expected cancel to interrupt the 10s backoff, took %v", elapsed)
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Errorf("expected exactly 1 attempt before cancel and none after, server saw %d", n)
	}
}

func TestCtxBoundsFallback(t *testing.T) {
	fallback, fallbackHits := newCountingServer(t, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		w.Write([]byte(`{"allowed":true}`))
	})
	newClient := func(primaryURL, fallbackURL string) (OsoClient, *hostRecorder) {
		rec := &hostRecorder{}
		return NewClientWithOptions(primaryURL, ctxTestApiKey, ClientOptions{
			FallbackUrl: fallbackURL,
			HttpClient:  &http.Client{Transport: rec, Timeout: 2 * time.Second},
		}), rec
	}

	// Control: a 400 from the primary goes to the fallback when ctx is live.
	badRequest, _ := newCountingServer(t, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"bad request"}`))
	})
	o, rec := newClient(badRequest.URL, fallback.URL)
	allowed, err := o.AuthorizeCtx(context.Background(), ctxTestActor, "read", ctxTestResource)
	if err != nil || !allowed {
		t.Fatalf("expected the fallback to answer allowed=true, got %v, %v", allowed, err)
	}
	if n := rec.count(fallback.URL); n != 1 {
		t.Fatalf("expected the fallback to be tried once, got %d", n)
	}

	// Deadline passes while the primary hangs.
	hanging, _ := newCountingServer(t, hangUntilClientGone)
	o, rec = newClient(hanging.URL, fallback.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected to return at about the 200ms deadline, took %v", elapsed)
	}
	if n := rec.count(fallback.URL); n != 0 {
		t.Errorf("expected the fallback not to be tried after the deadline, got %d", n)
	}

	// Cancelled after the primary has answered with a fallback-eligible error.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	cancelThenBadRequest, _ := newCountingServer(t, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		cancel()
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"bad request"}`))
	})
	o, rec = newClient(cancelThenBadRequest.URL, fallback.URL)
	_, err = o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if n := rec.count(fallback.URL); n != 0 {
		t.Errorf("expected the fallback not to be tried after cancel, got %d", n)
	}
	if n := atomic.LoadInt32(fallbackHits); n != 1 {
		t.Errorf("expected only the control request to reach the fallback server, got %d", n)
	}

	// The fallback request itself stops at the deadline.
	hangingFallback, _ := newCountingServer(t, hangUntilClientGone)
	o, rec = newClient(badRequest.URL, hangingFallback.URL)
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = o.AuthorizeCtx(ctx, ctxTestActor, "read", ctxTestResource)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from the fallback, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected the fallback to stop at about the 200ms deadline, took %v", elapsed)
	}
	if n := rec.count(hangingFallback.URL); n != 1 {
		t.Errorf("expected the fallback to be tried once, got %d", n)
	}
}

func TestListPageRetryAfterWaitHonorsCtx(t *testing.T) {
	srv, hits := newCountingServer(t, failsOnceThenAllows(http.StatusConflict, "1"))
	o := NewClient(srv.URL, ctxTestApiKey)
	page, err := o.ListPaginated(ctxTestActor, "read", "Repo", 10, nil)
	if err != nil || !reflect.DeepEqual(page.Results, []string{"1"}) {
		t.Fatalf("expected the page after waiting out Retry-After, got %v, %v", page, err)
	}
	if n := atomic.LoadInt32(hits); n != 2 {
		t.Fatalf("expected 2 requests, got %d", n)
	}

	// A deadline interrupts a 10s Retry-After wait.
	srv, hits = newCountingServer(t, failsOnceThenAllows(http.StatusConflict, "10"))
	o = NewClient(srv.URL, ctxTestApiKey)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = o.ListCtx(ctx, ctxTestActor, "read", "Repo", nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("expected the deadline to interrupt the 10s wait, took %v", elapsed)
	}
	if n := atomic.LoadInt32(hits); n > 1 {
		t.Errorf("expected no request after the deadline, got %d", n)
	}
}

type ctxMarkerKey struct{}

// ctxRecorder records the marker value carried by each outgoing request's context.
type ctxRecorder struct {
	mu   sync.Mutex
	seen []interface{}
}

func (c *ctxRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.seen = append(c.seen, r.Context().Value(ctxMarkerKey{}))
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (c *ctxRecorder) take() []interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := c.seen
	c.seen = nil
	return seen
}

func fakeOsoApi(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Request-ID", "req-1")
	switch r.URL.Path {
	case "/api/authorize":
		w.Write([]byte(`{"allowed":true}`))
	case "/api/list":
		var q listQuery
		json.NewDecoder(r.Body).Decode(&q)
		if q.PageToken == nil {
			w.Write([]byte(`{"results":["1"],"next_page_token":"page2"}`))
		} else {
			w.Write([]byte(`{"results":["2"],"next_page_token":null}`))
		}
	case "/api/actions":
		w.Write([]byte(`{"results":["read"]}`))
	case "/api/evaluate_query":
		w.Write([]byte(`{"results":[]}`))
	case "/api/authorize_query", "/api/list_query", "/api/actions_query", "/api/evaluate_query_local":
		w.Write([]byte(`{"sql":"SELECT 1"}`))
	case "/api/facts":
		w.Write([]byte(`[{"predicate":"has_role","args":[{"type":"User","id":"alice"}]}]`))
	case "/api/policy_metadata":
		w.Write([]byte(`{"metadata":{"resources":{"Repo":{"permissions":["read"],"roles":[],"relations":{}}}}}`))
	default:
		w.Write([]byte(`{"message":"ok"}`))
	}
}

// Every Ctx variant sends its requests with the caller's ctx and returns what its
// plain counterpart returns; the plain methods keep using a background context.
func TestCtxVariantsMatchPlainMethods(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(fakeOsoApi))
	defer srv.Close()
	rec := &ctxRecorder{}
	o := NewClientWithOptions(srv.URL, ctxTestApiKey, ClientOptions{HttpClient: &http.Client{Transport: rec}})

	actor, resource := ctxTestActor, ctxTestResource
	facts := []Fact{NewFact("is_public", resource)}
	fact := NewFact("has_role", actor, String("member"), resource)
	pattern := NewFactPattern("has_role", actor, nil, nil)
	batch := func(tx BatchTransaction) { tx.Insert(fact) }
	v := TypedVar("String")
	query := func() QueryBuilder { return o.BuildQuery(NewQueryFact("allow", actor, v, resource)) }
	expectedFirst := func() *AuthorizeOptions {
		ph := NewParityHandle()
		ph.Expect(true)
		return &AuthorizeOptions{ParityHandle: ph}
	}

	type result = interface{}
	cases := []struct {
		name    string
		plain   func() (result, error)
		withCtx func(ctx context.Context) (result, error)
	}{
		{"InsertCtx",
			func() (result, error) { return nil, o.Insert(fact) },
			func(ctx context.Context) (result, error) { return nil, o.InsertCtx(ctx, fact) }},
		{"DeleteCtx",
			func() (result, error) { return nil, o.Delete(pattern) },
			func(ctx context.Context) (result, error) { return nil, o.DeleteCtx(ctx, pattern) }},
		{"BatchCtx",
			func() (result, error) { return nil, o.Batch(batch) },
			func(ctx context.Context) (result, error) { return nil, o.BatchCtx(ctx, batch) }},
		{"GetCtx",
			func() (result, error) { return o.Get(pattern) },
			func(ctx context.Context) (result, error) { return o.GetCtx(ctx, pattern) }},
		{"PolicyCtx",
			func() (result, error) { return nil, o.Policy("actor User {}") },
			func(ctx context.Context) (result, error) { return nil, o.PolicyCtx(ctx, "actor User {}") }},
		{"GetPolicyMetadataCtx",
			func() (result, error) { return o.GetPolicyMetadata() },
			func(ctx context.Context) (result, error) { return o.GetPolicyMetadataCtx(ctx) }},
		{"ActionsCtx",
			func() (result, error) { return o.Actions(actor, resource) },
			func(ctx context.Context) (result, error) { return o.ActionsCtx(ctx, actor, resource) }},
		{"ActionsWithContextCtx",
			func() (result, error) { return o.ActionsWithContext(actor, resource, facts) },
			func(ctx context.Context) (result, error) { return o.ActionsWithContextCtx(ctx, actor, resource, facts) }},
		{"AuthorizeCtx",
			func() (result, error) { return o.Authorize(actor, "read", resource) },
			func(ctx context.Context) (result, error) { return o.AuthorizeCtx(ctx, actor, "read", resource) }},
		{"AuthorizeWithContextCtx",
			func() (result, error) { return o.AuthorizeWithContext(actor, "read", resource, facts) },
			func(ctx context.Context) (result, error) {
				return o.AuthorizeWithContextCtx(ctx, actor, "read", resource, facts)
			}},
		// Expect before Authorize: the expectation is sent within the authorize call.
		{"AuthorizeWithOptionsCtx",
			func() (result, error) { return o.AuthorizeWithOptions(actor, "read", resource, expectedFirst()) },
			func(ctx context.Context) (result, error) {
				return o.AuthorizeWithOptionsCtx(ctx, actor, "read", resource, expectedFirst())
			}},
		{"ParityHandle.ExpectCtx",
			func() (result, error) {
				ph := NewParityHandle()
				if _, err := o.AuthorizeWithOptions(actor, "read", resource, &AuthorizeOptions{ParityHandle: ph}); err != nil {
					return nil, err
				}
				return nil, ph.Expect(true)
			},
			func(ctx context.Context) (result, error) {
				ph := NewParityHandle()
				if _, err := o.AuthorizeWithOptionsCtx(ctx, actor, "read", resource, &AuthorizeOptions{ParityHandle: ph}); err != nil {
					return nil, err
				}
				return nil, ph.ExpectCtx(ctx, true)
			}},
		{"ListCtx",
			func() (result, error) { return o.List(actor, "read", "Repo", nil) },
			func(ctx context.Context) (result, error) { return o.ListCtx(ctx, actor, "read", "Repo", nil) }},
		{"ListWithContextCtx",
			func() (result, error) { return o.ListWithContext(actor, "read", "Repo", facts) },
			func(ctx context.Context) (result, error) {
				return o.ListWithContextCtx(ctx, actor, "read", "Repo", facts)
			}},
		{"ListPaginatedCtx",
			func() (result, error) { return o.ListPaginated(actor, "read", "Repo", 1, nil) },
			func(ctx context.Context) (result, error) {
				return o.ListPaginatedCtx(ctx, actor, "read", "Repo", 1, nil)
			}},
		{"ListPaginatedWithContextCtx",
			func() (result, error) { return o.ListPaginatedWithContext(actor, "read", "Repo", 1, nil, facts) },
			func(ctx context.Context) (result, error) {
				return o.ListPaginatedWithContextCtx(ctx, actor, "read", "Repo", 1, nil, facts)
			}},
		{"AuthorizeLocalCtx",
			func() (result, error) { return o.AuthorizeLocal(actor, "read", resource) },
			func(ctx context.Context) (result, error) { return o.AuthorizeLocalCtx(ctx, actor, "read", resource) }},
		{"AuthorizeLocalWithContextCtx",
			func() (result, error) { return o.AuthorizeLocalWithContext(actor, "read", resource, facts) },
			func(ctx context.Context) (result, error) {
				return o.AuthorizeLocalWithContextCtx(ctx, actor, "read", resource, facts)
			}},
		{"AuthorizeLocalWithOptionsCtx",
			func() (result, error) { return o.AuthorizeLocalWithOptions(actor, "read", resource, expectedFirst()) },
			func(ctx context.Context) (result, error) {
				return o.AuthorizeLocalWithOptionsCtx(ctx, actor, "read", resource, expectedFirst())
			}},
		{"ListLocalCtx",
			func() (result, error) { return o.ListLocal(actor, "read", "Repo", "id") },
			func(ctx context.Context) (result, error) { return o.ListLocalCtx(ctx, actor, "read", "Repo", "id") }},
		{"ListLocalWithContextCtx",
			func() (result, error) { return o.ListLocalWithContext(actor, "read", "Repo", "id", facts) },
			func(ctx context.Context) (result, error) {
				return o.ListLocalWithContextCtx(ctx, actor, "read", "Repo", "id", facts)
			}},
		{"ActionsLocalCtx",
			func() (result, error) { return o.ActionsLocal(actor, resource) },
			func(ctx context.Context) (result, error) { return o.ActionsLocalCtx(ctx, actor, resource) }},
		{"ActionsLocalWithContextCtx",
			func() (result, error) { return o.ActionsLocalWithContext(actor, resource, facts) },
			func(ctx context.Context) (result, error) {
				return o.ActionsLocalWithContextCtx(ctx, actor, resource, facts)
			}},
		{"QueryBuilder.EvaluateExistsCtx",
			func() (result, error) { return query().EvaluateExists() },
			func(ctx context.Context) (result, error) { return query().EvaluateExistsCtx(ctx) }},
		{"QueryBuilder.EvaluateValuesCtx",
			func() (result, error) { return query().EvaluateValues(v) },
			func(ctx context.Context) (result, error) { return query().EvaluateValuesCtx(ctx, v) }},
		{"QueryBuilder.EvaluateCombinationsCtx",
			func() (result, error) { return query().EvaluateCombinations([]Variable{v}) },
			func(ctx context.Context) (result, error) { return query().EvaluateCombinationsCtx(ctx, []Variable{v}) }},
		{"QueryBuilder.EvaluateCtx",
			func() (result, error) {
				var out []string
				err := query().Evaluate(&out, v)
				return out, err
			},
			func(ctx context.Context) (result, error) {
				var out []string
				err := query().EvaluateCtx(ctx, &out, v)
				return out, err
			}},
		{"QueryBuilder.EvaluateLocalSelectCtx",
			func() (result, error) { return query().EvaluateLocalSelect(map[string]Variable{"action": v}) },
			func(ctx context.Context) (result, error) {
				return query().EvaluateLocalSelectCtx(ctx, map[string]Variable{"action": v})
			}},
		{"QueryBuilder.EvaluateLocalFilterCtx",
			func() (result, error) { return query().EvaluateLocalFilter("action", v) },
			func(ctx context.Context) (result, error) { return query().EvaluateLocalFilterCtx(ctx, "action", v) }},
	}

	covered := map[string]bool{}
	ctx := context.WithValue(context.Background(), ctxMarkerKey{}, "caller")
	for _, c := range cases {
		covered[c.name] = true

		plainResult, err := c.plain()
		if err != nil {
			t.Errorf("%s: plain method failed: %v", c.name, err)
			continue
		}
		plainSeen := rec.take()

		ctxResult, err := c.withCtx(ctx)
		if err != nil {
			t.Errorf("%s: failed: %v", c.name, err)
			continue
		}
		ctxSeen := rec.take()

		if !reflect.DeepEqual(plainResult, ctxResult) {
			t.Errorf("%s: returned %#v, plain method returned %#v", c.name, ctxResult, plainResult)
		}
		if len(ctxSeen) == 0 || len(ctxSeen) != len(plainSeen) {
			t.Errorf("%s: made %d requests, plain method made %d", c.name, len(ctxSeen), len(plainSeen))
		}
		for _, marker := range ctxSeen {
			if marker != "caller" {
				t.Errorf("%s: a request was sent without the caller's ctx", c.name)
			}
		}
		for _, marker := range plainSeen {
			if marker != nil {
				t.Errorf("%s: plain method sent a request with an unexpected ctx", c.name)
			}
		}
	}

	iface := reflect.TypeOf((*OsoClient)(nil)).Elem()
	for i := 0; i < iface.NumMethod(); i++ {
		if name := iface.Method(i).Name; strings.HasSuffix(name, "Ctx") && !covered[name] {
			t.Errorf("%s is not exercised by this test", name)
		}
	}
}

// Guards against adding a network method without a Ctx twin of the same shape.
func TestEveryNetworkMethodHasCtxVariant(t *testing.T) {
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	check := func(typ reflect.Type, receiverArgs int, include func(name string) bool) {
		for i := 0; i < typ.NumMethod(); i++ {
			plain := typ.Method(i)
			if strings.HasSuffix(plain.Name, "Ctx") || !include(plain.Name) {
				continue
			}
			withCtx, ok := typ.MethodByName(plain.Name + "Ctx")
			if !ok {
				t.Errorf("%v.%s has no Ctx variant", typ, plain.Name)
				continue
			}
			p, c := plain.Type, withCtx.Type
			if c.NumIn() != p.NumIn()+1 || c.In(receiverArgs) != ctxType || c.NumOut() != p.NumOut() {
				t.Errorf("%v.%sCtx should take ctx first and otherwise match %s", typ, plain.Name, plain.Name)
				continue
			}
			for j := receiverArgs; j < p.NumIn(); j++ {
				if p.In(j) != c.In(j+1) {
					t.Errorf("%v.%sCtx parameter %d differs from %s", typ, plain.Name, j, plain.Name)
				}
			}
			for j := 0; j < p.NumOut(); j++ {
				if p.Out(j) != c.Out(j) {
					t.Errorf("%v.%sCtx result %d differs from %s", typ, plain.Name, j, plain.Name)
				}
			}
		}
	}

	check(reflect.TypeOf((*OsoClient)(nil)).Elem(), 0, func(name string) bool { return name != "BuildQuery" })
	check(reflect.TypeOf(OsoClientImpl{}), 1, func(name string) bool { return name != "BuildQuery" })
	check(reflect.TypeOf(QueryBuilder{}), 1, func(name string) bool { return strings.HasPrefix(name, "Evaluate") })
	check(reflect.TypeOf(&ParityHandle{}), 1, func(name string) bool { return name == "Expect" })
}
