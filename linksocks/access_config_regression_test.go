package linksocks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestAccessConfigRejectedUpdatePreservesRules(t *testing.T) {
	url, srv := newTestAPIServer(t, "primary", nil)
	initial := []byte(`{"entry":[{"addrs":["192.0.2.0/24"],"ports":[443]}],"dial":[{"addrs":["198.51.100.0/24"],"ports":[443]}]}`)
	if code, body := apiRequest(t, http.MethodPut, url+"/api/config/access", "primary", initial); code != http.StatusOK {
		t.Fatalf("initial configuration: status %d, body %s", code, body)
	}

	entryBefore := srv.relay.EntryAccessControl().RawRules()
	dialBefore := srv.relay.DialAccessControl().RawRules()
	update := []byte(`{"entry":[{"addrs":["203.0.113.0/24"],"ports":[80]}],"dial":[{"addrs":["invalid-address"]}]}`)
	if code, body := apiRequest(t, http.MethodPut, url+"/api/config/access", "primary", update); code != http.StatusBadRequest {
		t.Fatalf("invalid configuration: status %d, body %s", code, body)
	}

	entry := srv.relay.EntryAccessControl()
	if !reflect.DeepEqual(entry.RawRules(), entryBefore) {
		t.Errorf("rejected update changed entry rules: got %+v, want %+v", entry.RawRules(), entryBefore)
	}
	if !entry.Allow("192.0.2.1", 443) || entry.Allow("203.0.113.1", 80) {
		t.Error("rejected update changed effective entry policy")
	}
	if dial := srv.relay.DialAccessControl().RawRules(); !reflect.DeepEqual(dial, dialBefore) {
		t.Errorf("rejected update changed dial rules: got %+v, want %+v", dial, dialBefore)
	}
}

func TestAccessControlRuleSnapshotsAreIndependent(t *testing.T) {
	for _, source := range []string{"constructor input", "RawRules output"} {
		t.Run(source, func(t *testing.T) {
			original := []AccessRule{{Addrs: []string{"192.0.2.0/24"}, Ports: []PortSpec{SinglePort(443)}}}
			ac, err := NewAccessControl(original)
			if err != nil {
				t.Fatal(err)
			}
			want := []AccessRule{{Addrs: []string{"192.0.2.0/24"}, Ports: []PortSpec{SinglePort(443)}}}

			rules := original
			if source == "RawRules output" {
				rules = ac.RawRules()
			}
			rules[0].Addrs[0] = "203.0.113.0/24"
			rules[0].Ports[0] = SinglePort(80)

			if got := ac.RawRules(); !reflect.DeepEqual(got, want) {
				t.Errorf("mutating %s changed stored rules: got %+v, want %+v", source, got, want)
			}
			if !ac.Allow("192.0.2.1", 443) || ac.Allow("203.0.113.1", 80) {
				t.Error("effective policy differs from original rules")
			}
		})
	}
}

func TestPortSpecRejectsExtraRangeElements(t *testing.T) {
	for _, input := range []string{"[80,90,100]", "[80,90,\"invalid\"]"} {
		t.Run(input, func(t *testing.T) {
			var spec PortSpec
			if err := json.Unmarshal([]byte(input), &spec); err == nil {
				t.Errorf("accepted malformed port range %s as %+v", input, spec)
			}
		})
	}
}

func TestAccessControlRejectsDescendingAddressRanges(t *testing.T) {
	for _, input := range []string{
		"192.0.2.200-192.0.2.100",
		"192.0.2.200-100",
		"2001:db8::2-2001:db8::1",
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := NewAccessControl([]AccessRule{{Addrs: []string{input}}}); err == nil {
				t.Errorf("accepted descending address range %q", input)
			}
		})
	}
}

func TestAccessConfigConcurrentSnapshots(t *testing.T) {
	_, srv := newTestAPIServer(t, "primary", nil)
	handler := NewAPIHandler(srv, "primary")
	request := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/config/access", strings.NewReader(body))
		req.Header.Set("X-API-Key", "primary")
		rec := httptest.NewRecorder()
		handler.handleConfigAccess(rec, req)
		return rec
	}

	const first = `{"entry":[{"ports":[443]}],"dial":[{"ports":[443]}]}`
	const second = `{"entry":[{"ports":[8443]}],"dial":[{"ports":[8443]}]}`
	if rec := request(http.MethodPut, first); rec.Code != http.StatusOK {
		t.Fatalf("initial configuration: %d %s", rec.Code, rec.Body.String())
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, body := range []string{first, second} {
		wg.Go(func() {
			<-start
			for i := 0; i < 200; i++ {
				if rec := request(http.MethodPut, body); rec.Code != http.StatusOK {
					t.Errorf("configuration update: %d %s", rec.Code, rec.Body.String())
					return
				}
			}
		})
	}
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			<-start
			for j := 0; j < 200; j++ {
				rec := request(http.MethodGet, "")
				var resp AccessConfigResponse
				if rec.Code != http.StatusOK {
					t.Errorf("configuration query: %d %s", rec.Code, rec.Body.String())
					return
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Errorf("decode configuration: %v", err)
					return
				}
				if len(resp.Entry) != 1 || len(resp.Dial) != 1 ||
					len(resp.Entry[0].Ports) != 1 || len(resp.Dial[0].Ports) != 1 ||
					resp.Entry[0].Ports[0] != resp.Dial[0].Ports[0] {
					t.Errorf("inconsistent configuration snapshot: %+v", resp)
					return
				}
				port := resp.Entry[0].Ports[0]
				if port != SinglePort(443) && port != SinglePort(8443) {
					t.Errorf("unexpected configuration snapshot: %+v", resp)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestAccessConfigConcurrentPartialUpdates(t *testing.T) {
	_, srv := newTestAPIServer(t, "primary", nil)
	handler := NewAPIHandler(srv, "primary")
	put := func(body string) {
		req := httptest.NewRequest(http.MethodPut, "/api/config/access", strings.NewReader(body))
		req.Header.Set("X-API-Key", "primary")
		rec := httptest.NewRecorder()
		handler.handleConfigAccess(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("configuration update: %d %s", rec.Code, rec.Body.String())
		}
	}

	for i := 0; i < 100; i++ {
		put(`{"entry":[{"ports":[80]}],"dial":[{"ports":[80]}]}`)
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			put(`{"entry":[{"ports":[443]}]}`)
		})
		wg.Go(func() {
			<-start
			put(`{"dial":[{"ports":[8443]}]}`)
		})
		close(start)
		wg.Wait()

		entry, dial := srv.relay.accessControls()
		if !reflect.DeepEqual(entry.RawRules(), []AccessRule{{Ports: []PortSpec{SinglePort(443)}}}) ||
			!reflect.DeepEqual(dial.RawRules(), []AccessRule{{Ports: []PortSpec{SinglePort(8443)}}}) {
			t.Fatalf("concurrent partial updates lost a rule: entry=%+v dial=%+v", entry.RawRules(), dial.RawRules())
		}
	}
}
