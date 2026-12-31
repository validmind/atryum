package invocation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/store"
)

// checkConcurrentSameOutcome sends two reports of the same outcome for one
// call at once, each with its own result, both having read the call before
// either writes: a resent final report overlapping the first (a client
// timeout, a proxy 504). One is recorded, with one event, and both callers
// get the recorded result, as a later repeat would: the second report never
// overwrites the first one's result.
func checkConcurrentSameOutcome(t *testing.T, newSvc func(t *testing.T) (*invocation.Service, *gatedRepo)) {
	t.Helper()
	for _, tc := range []struct {
		report string
		status invocation.Status
		event  string
	}{
		{"completed", invocation.StatusSucceeded, "invocation.succeeded"},
		{"failed", invocation.StatusFailed, "invocation.failed"},
		{"cancelled", invocation.StatusCancelled, "invocation.cancelled"},
	} {
		t.Run(tc.report, func(t *testing.T) {
			svc, gate := newSvc(t)
			ctx := context.Background()
			id := submitExternal(t, svc, "")
			if err := svc.Approve(ctx, id, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RecordExecution(ctx, id, invocation.ExternalExecutionUpdate{ExecutionStatus: "running"}); err != nil {
				t.Fatal(err)
			}

			reports := []invocation.ExternalExecutionUpdate{
				{ExecutionStatus: tc.report, Result: json.RawMessage(`{"by":"first"}`), Error: json.RawMessage(`{"by":"first"}`)},
				{ExecutionStatus: tc.report, Result: json.RawMessage(`{"by":"second"}`), Error: json.RawMessage(`{"by":"second"}`)},
			}
			gate.arm(len(reports))
			resps := make([]invocation.InvocationResponse, len(reports))
			errs := make([]error, len(reports))
			var wg sync.WaitGroup
			for i, u := range reports {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resps[i], errs[i] = svc.RecordExecution(ctx, id, u)
				}()
			}
			wg.Wait()
			gate.n = 0

			for i, err := range errs {
				if err != nil {
					t.Fatalf("report %d: err = %v, want the idempotent no-op", i, err)
				}
			}
			if n := countEvents(t, svc, id, tc.event); n != 1 {
				t.Fatalf("%s events = %d, want exactly 1", tc.event, n)
			}
			got := getInvocation(t, svc, id)
			stored := got.Result
			if tc.status != invocation.StatusSucceeded {
				stored = got.Error
			}
			if got.Status != tc.status || (string(stored) != `{"by":"first"}` && string(stored) != `{"by":"second"}`) {
				t.Fatalf("recorded %q %s, want %q with one report's result", got.Status, stored, tc.status)
			}
			for i, r := range resps {
				answered := r.Result
				if tc.status != invocation.StatusSucceeded {
					answered = r.Error
				}
				if r.Status != tc.status || string(answered) != string(stored) {
					t.Fatalf("report %d answered %q %s, want the recorded %q %s", i, r.Status, answered, tc.status, stored)
				}
			}
		})
	}
}

func TestRecordExecutionConcurrentSameOutcomeRecordsOne(t *testing.T) {
	checkConcurrentSameOutcome(t, func(t *testing.T) (*invocation.Service, *gatedRepo) {
		db := newSQLiteTestDB(t)
		gate := newGatedRepo(store.NewInvocationRepo(db))
		return invocation.NewService(gate, store.NewEventRepo(db), nil, nil, nil, 5*time.Second, nil, nil, nil, nil), gate
	})
}

// heldMCP is an upstream whose tools/call waits until release is closed,
// after signalling on called.
func heldMCP(t *testing.T) (srv *httptest.Server, called chan struct{}, release chan struct{}) {
	t.Helper()
	called, release = make(chan struct{}, 1), make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"serverInfo": map[string]any{"name": "fake", "version": "0"}, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			called <- struct{}{}
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ran"}}}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, called, release
}

// finishElsewhere records id as cancelled from whatever status it is in, as
// another writer would.
func finishElsewhere(t *testing.T, repo *store.InvocationRepo, id string) invocation.Invocation {
	t.Helper()
	return finishElsewhereCtx(context.Background(), t, repo, id)
}

// finishElsewhereCtx is finishElsewhere writing with ctx (which may carry a
// transaction to join).
func finishElsewhereCtx(ctx context.Context, t *testing.T, repo *store.InvocationRepo, id string) invocation.Invocation {
	t.Helper()
	cur, err := repo.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	from := cur.Status
	done := time.Now().UTC()
	cur.Status = invocation.StatusCancelled
	cur.CompletedAt = &done
	cur.Error = json.RawMessage(`{"by":"elsewhere"}`)
	if ok, err := repo.UpdateResultFrom(ctx, cur, from); err != nil || !ok {
		t.Fatalf("finishing elsewhere: ok=%v err=%v", ok, err)
	}
	return cur
}

// requireUnchanged fails unless id is still the record finishElsewhere wrote,
// with no succeeded, failed or denied event after it.
func requireUnchanged(t *testing.T, svc *invocation.Service, id string) {
	t.Helper()
	got := getInvocation(t, svc, id)
	if got.Status != invocation.StatusCancelled || string(got.Error) != `{"by":"elsewhere"}` || len(got.Result) != 0 {
		t.Fatalf("finished record overwritten: %q result %s error %s", got.Status, got.Result, got.Error)
	}
	for _, e := range []string{"invocation.succeeded", "invocation.failed", "invocation.denied", "invocation.executing", "invocation.pending_approval"} {
		if n := countEvents(t, svc, id, e); n != 0 {
			t.Fatalf("%d %s events after the call was finished elsewhere, want 0", n, e)
		}
	}
}

type proxyReplica func(t *testing.T, upstreamURL string) (*invocation.Service, *store.InvocationRepo)

// checkProxiedFinishedRecordNeverChanges finishes a proxied call from outside
// while Atryum is still deciding it or running its tool, and checks that
// Atryum's own write for the call (deny, execute, hold for approval, record
// the tool's outcome) never overwrites that finished record.
func checkProxiedFinishedRecordNeverChanges(t *testing.T, newSvc proxyReplica) {
	t.Helper()
	// While deciding: the row is received; the decider's verdict leads to
	// denyByPolicy, executeNow or waitForHumanApproval.
	for _, v := range []invocation.Verdict{invocation.VerdictDeny, invocation.VerdictAllow, invocation.VerdictPending} {
		t.Run("while_deciding_"+string(v), func(t *testing.T) {
			upstream, calls := fakeMCP(t)
			svc, repo := newSvc(t, upstream.URL)
			var id string
			svc.SetDecider(func(_ context.Context, c invocation.ToolCall) (invocation.Decision, error) {
				id = c.InvocationID
				finishElsewhere(t, repo, id)
				return invocation.Decision{Verdict: v, Reason: "test", ReviewID: "rev_1"}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = svc.Invoke(ctx, invocation.CreateInvocationRequest{Server: "bank", Tool: "pay", Input: map[string]any{"amount": 5}})
			if calls.Load() != 0 {
				t.Fatalf("upstream called %d times for a call finished before it ran", calls.Load())
			}
			requireUnchanged(t, svc, id)
		})
	}

	// Between recording the decision and holding the call: the row is still
	// received when the decision commits; waitForHumanApproval's write that
	// holds it must not overwrite a call finished by then. The finish joins
	// the decision's transaction (through the event hook) to land in between.
	t.Run("before_hold", func(t *testing.T) {
		upstream, calls := fakeMCP(t)
		svc, repo := newSvc(t, upstream.URL)
		var id string
		svc.SetDecider(func(_ context.Context, c invocation.ToolCall) (invocation.Decision, error) {
			id = c.InvocationID
			return invocation.Decision{Verdict: invocation.VerdictPending, Reason: "test", ReviewID: "rev_1"}, nil
		})
		svc.SetEventHook(func(ctx context.Context, _ *sql.Tx, c invocation.Change) error {
			if c.Type == "invocation.received" {
				finishElsewhereCtx(ctx, t, repo, c.Invocation.InvocationID)
			}
			return nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = svc.Invoke(ctx, invocation.CreateInvocationRequest{Server: "bank", Tool: "pay", Input: map[string]any{"amount": 5}})
		if calls.Load() != 0 {
			t.Fatalf("upstream called %d times for a call finished before it ran", calls.Load())
		}
		requireUnchanged(t, svc, id)
	})

	// While the tool runs: the row is executing; finishExecution records the
	// upstream's reply.
	t.Run("while_running", func(t *testing.T) {
		upstream, called, release := heldMCP(t)
		svc, repo := newSvc(t, upstream.URL)
		var id atomic.Value
		svc.SetDecider(func(_ context.Context, c invocation.ToolCall) (invocation.Decision, error) {
			id.Store(c.InvocationID)
			return invocation.Decision{Verdict: invocation.VerdictAllow, Reason: "test"}, nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := svc.Invoke(context.Background(), invocation.CreateInvocationRequest{Server: "bank", Tool: "pay", Input: map[string]any{"amount": 5}})
			done <- err
		}()
		select {
		case <-called:
		case <-time.After(5 * time.Second):
			t.Fatal("upstream never called")
		}
		finishElsewhere(t, repo, id.Load().(string))
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		got := getInvocation(t, svc, id.Load().(string))
		if got.Status != invocation.StatusCancelled || string(got.Error) != `{"by":"elsewhere"}` || len(got.Result) != 0 {
			t.Fatalf("finished record overwritten: %q result %s error %s", got.Status, got.Result, got.Error)
		}
		for _, e := range []string{"invocation.succeeded", "invocation.failed"} {
			if n := countEvents(t, svc, id.Load().(string), e); n != 0 {
				t.Fatalf("%d %s events after the call was finished elsewhere, want 0", n, e)
			}
		}
	})
}

func TestProxiedFinishedRecordNeverChanges(t *testing.T) {
	checkProxiedFinishedRecordNeverChanges(t, func(t *testing.T, upstreamURL string) (*invocation.Service, *store.InvocationRepo) {
		db := newSQLiteTestDB(t)
		return newHookedService(t, db, upstreamURL), store.NewInvocationRepo(db)
	})
}
