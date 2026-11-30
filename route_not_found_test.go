package referencestore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A service with no route for a row answers with Go's own "404 page not
// found", never with its own "not found" body. That is a wrong route or a
// wrong address, so it is an error, never a miss: read as a miss it would
// hide every chip of the type, and be cached as one.
func TestARouteTheServiceLacksIsAnErrorNotAMiss(t *testing.T) {
	// A Go service that serves something else at this address.
	other := httptest.NewServer(http.NewServeMux())
	defer other.Close()
	resolver := &Resolver{Types: Types, ServiceURLs: map[string]string{"prediction-store": other.URL, "photo-store": other.URL},
		HTTPClient: http.DefaultClient, Credentials: &Credentials{}, LookupTimeout: time.Second,
		RecordTTL: time.Minute, MissTTL: time.Minute, Concurrency: 1}
	caller := Caller{Unchecked: true}
	for range 2 { // the second ask shows nothing was cached
		results, errs := resolver.Resolve(context.Background(), caller, []string{"prediction_000001"})
		if len(results["prediction_000001"]) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error, "no route") {
			t.Fatalf("results=%v errors=%v", results, errs)
		}
	}
	// photo-store holds the photo but has no picture route at this path.
	photos := http.NewServeMux()
	photos.HandleFunc("GET /photos/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"` + r.PathValue("id") + `"}`))
	})
	photoStore := httptest.NewServer(photos)
	defer photoStore.Close()
	resolver.ServiceURLs["photo-store"] = photoStore.URL
	if _, _, err := resolver.Attachment(context.Background(), caller, "photo_000001"); err == nil || !strings.Contains(err.Error(), "no route GET /photos/{id}/thumbnail") {
		t.Fatalf("attachment error=%v", err)
	}
}

// A store's own 404 for an id it does not hold is still a miss.
func TestAStoresOwnNotFoundIsAMiss(t *testing.T) {
	stores := newStores(t)
	resolver := &Resolver{Types: Types, ServiceURLs: map[string]string{"prediction-store": stores.server.URL},
		HTTPClient: http.DefaultClient, Credentials: &Credentials{}, LookupTimeout: time.Second,
		RecordTTL: time.Minute, MissTTL: time.Minute, Concurrency: 1}
	results, errs := resolver.Resolve(context.Background(), Caller{Unchecked: true}, []string{"prediction_000009"})
	if len(results["prediction_000009"]) != 0 || len(errs) != 0 {
		t.Fatalf("results=%v errors=%v", results, errs)
	}
}

// A picture route whose record has no picture answers the store's own 404,
// as possession-store does: no attachment, not an error.
func TestARecordWithNoPictureHasNoAttachment(t *testing.T) {
	s := newStores(t)
	possessions := http.NewServeMux()
	possessions.HandleFunc("GET /possessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"` + r.PathValue("id") + `","name":"a lamp"}`))
	})
	possessions.HandleFunc("GET /possessions/{id}/image", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"not found: ` + r.PathValue("id") + ` has no photo"}`))
	})
	store := httptest.NewServer(possessions)
	defer store.Close()
	resolver := &Resolver{Types: Types, ServiceURLs: map[string]string{"possession-store": store.URL},
		HTTPClient: http.DefaultClient, Credentials: &Credentials{}, LookupTimeout: time.Second,
		RecordTTL: time.Minute, MissTTL: time.Minute, Concurrency: 1,
		Access: &AccessChecker{PrincipalStoreURL: s.server.URL, GrantStoreURL: s.server.URL, HTTPClient: http.DefaultClient, TTL: time.Minute}}
	if _, _, err := resolver.Attachment(context.Background(), Caller{Unchecked: true}, "possession_000001"); err != ErrNoAttachment {
		t.Fatalf("attachment error=%v, want ErrNoAttachment", err)
	}
}

// The query is appended to a search route, so the route must end where a
// value goes: "/machines" would ask for "/machinesfoo".
func TestASearchRouteEndsWhereTheQueryGoes(t *testing.T) {
	for _, row := range Types {
		if row.Search != "" && !strings.HasSuffix(row.Search, "=") {
			t.Errorf("type %s: search %q does not end in =", row.Type, row.Search)
		}
	}
	bad := []ReferenceType{{Type: "machine", Service: "llm-bridge-server", Search: "/machines", Access: AccessByGrant}}
	if err := ValidateReferenceConfiguration(bad, nil, nil); err == nil {
		t.Error("a search route the query cannot be appended to was accepted")
	}
}

// An owner that answers 403 to the caller refuses the record: the match says
// it exists and carries nothing else. llm-bridge-server answers 404 instead,
// so this owner is made up.
func TestAnOwnersForbiddenIsARefusal(t *testing.T) {
	owner := http.NewServeMux()
	owner.HandleFunc("GET /things/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(PrincipalIDHeader) != "principal_000001" {
			http.Error(w, `{"error":"not yours"}`, http.StatusForbidden)
			return
		}
		w.Write([]byte(`{"id":"` + r.PathValue("id") + `","name":"a thing"}`))
	})
	store := httptest.NewServer(owner)
	defer store.Close()
	row := ReferenceType{Type: "thing", Service: "thing-store", Get: "/things/{id}", IDPatterns: []string{`thing_\d{6,}`},
		LabelField: "name", Access: AccessByOwner}
	row.compiled = []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:thing_\d{6,})$`)}
	resolver := &Resolver{Types: []ReferenceType{row}, ServiceURLs: map[string]string{"thing-store": store.URL},
		HTTPClient: http.DefaultClient, Credentials: &Credentials{}, LookupTimeout: time.Second,
		RecordTTL: time.Minute, MissTTL: time.Minute, Concurrency: 1}
	results, errs := resolver.Resolve(context.Background(), Caller{PrincipalID: "principal_000003"}, []string{"thing_000001"})
	if m := results["thing_000001"]; len(errs) != 0 || len(m) != 1 || !m[0].Refused || m[0].Data != nil || m[0].Label != "" {
		t.Fatalf("another principal: %+v errors=%v", m, errs)
	}
	results, _ = resolver.Resolve(context.Background(), Caller{PrincipalID: "principal_000001"}, []string{"thing_000001"})
	if m := results["thing_000001"]; len(m) != 1 || m[0].Refused || m[0].Label != "a thing" {
		t.Fatalf("the owner: %+v", m)
	}
}
