package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

type groupFixture struct {
	testBackend
	mu    sync.Mutex
	pools []string
}

func (b *groupFixture) Create(_ context.Context, req CreateOptions) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pools = append(b.pools, req.Pool)
	return uuid.NewString(), nil
}
func TestHTTPGroupUsesAuthenticatedTemplate(t *testing.T) {
	backend := &groupFixture{}
	token := randomToken(t)
	h := Handler(&Service{Backend: backend, RestorePool: "testpool"}, token)
	post := func(auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/groups", strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if got := post("", `{"count":5}`).Code; got != 401 {
		t.Fatal(got)
	}
	for _, body := range []string{`{"count":0}`, `{"count":6}`, `{"count":1,"env":[]}`, `{"count":2,"restore_pool":"foreign"}`} {
		if got := post(token, body).Code; got < 400 {
			t.Fatal(got)
		}
	}
	if len(backend.pools) != 0 {
		t.Fatal("unauthorized allocations")
	}
	resp := post(token, `{"count":5,"restore_pool":"testpool"}`)
	if resp.Code != 201 {
		t.Fatal(resp.Code)
	}
	var out struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	unique := map[string]bool{}
	for _, id := range out.IDs {
		if _, err := uuid.Parse(id); err != nil {
			t.Fatal(err)
		}
		unique[id] = true
	}
	if len(unique) != 5 || len(backend.pools) != 5 {
		t.Fatal("missing group members")
	}
	for _, v := range backend.pools {
		if v != "testpool" {
			t.Fatal("incorrect restore pool")
		}
	}
}
