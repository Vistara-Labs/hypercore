package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	"vistara-node/internal/warmpool"
)

type fakeWarm struct {
	ready    int
	released []string
	next     int
}

func (f *fakeWarm) AcquireGroup(_ context.Context, n int) ([]warmpool.Lease, error) {
	if n > f.ready {
		return nil, warmpool.ErrEmpty
	}
	f.ready -= n
	out := make([]warmpool.Lease, n)
	for i := range out {
		f.next++
		out[i] = warmpool.Lease{ID: fmt.Sprint("guest-", f.next), Namespace: "warm-ns", Token: fmt.Sprint("token-", f.next)}
	}
	return out, nil
}

func (f *fakeWarm) Release(_ context.Context, token string) error {
	f.released = append(f.released, token)
	return nil
}

func TestWarmGroupPlacementLeasesAndReleasesEveryMember(t *testing.T) {
	warm := &fakeWarm{ready: 5}
	a := &Agent{logger: log.New(), placement: &PlacementConfig{Token: "secret", Warm: warm}}
	g, err := a.placeGroup(context.Background(), groupRequest{Count: 5, Roles: []string{"a", "b", "c", "d", "e"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Members) != 5 || g.Members[4].Role != "e" || g.Members[0].Namespace != "warm-ns" || g.Members[0].URL != "" {
		t.Fatalf("unexpected members %+v", g.Members)
	}
	if _, err := a.placeGroup(context.Background(), groupRequest{Count: 1}); !errors.Is(err, warmpool.ErrEmpty) {
		t.Fatalf("empty pool returned %v", err)
	}

	mux := http.NewServeMux()
	a.registerGroups(mux)
	peersReq := httptest.NewRecorder()
	mux.ServeHTTP(peersReq, httptest.NewRequest("GET", "/groups/"+g.GroupID+"/peers", nil))
	if peersReq.Code != 200 || !strings.Contains(peersReq.Body.String(), `"role":"c"`) || strings.Contains(peersReq.Body.String(), "token-") {
		t.Fatalf("peer listing %d %s", peersReq.Code, peersReq.Body)
	}
	del := httptest.NewRecorder()
	mux.ServeHTTP(del, httptest.NewRequest("DELETE", "/groups/"+g.GroupID, nil))
	if del.Code != http.StatusNoContent || len(warm.released) != 5 {
		t.Fatalf("release %d released %v", del.Code, warm.released)
	}
	again := httptest.NewRecorder()
	mux.ServeHTTP(again, httptest.NewRequest("DELETE", "/groups/"+g.GroupID, nil))
	if again.Code != 404 || len(warm.released) != 5 {
		t.Fatalf("second release %d released %v", again.Code, warm.released)
	}
}
