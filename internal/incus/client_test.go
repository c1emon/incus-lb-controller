package incus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A synchronous API double exercises SDK routing, response parsing and If-Match.
type apiDouble struct {
	t                      *testing.T
	networkProject         string
	object                 *api.NetworkLoadBalancer
	tag                    int
	puts, posts, deletes   int
	afterCreate            func(*api.NetworkLoadBalancer) int
	staleTag               bool
	createFailure          int
	readAfterCreateFailure int
	deleteFailure          int
	vanishBeforeDelete     bool
	gets                   int
	untrusted              bool
	extensions             []string
	loseResponseFor        string
	proxyMethod            string
	proxyStatus            int
	hideNetworkOnVIPRead   bool
	networkHidden          bool
	objectResponse         json.RawMessage
	listResponse           string
	hideNetworkAfterList   bool
	forwardAddress         string
	forwardStatus          int
}

func (f *apiDouble) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	send := func(code int, value any) {
		w.WriteHeader(code)
		if code >= 400 {
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": "private server diagnostic", "error_code": code})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": value})
	}
	if len(r.TLS.PeerCertificates) == 0 {
		send(403, nil)
		return
	}
	if r.URL.Path == "/1.0" {
		if r.Header.Get("X-Incus-authenticated") != "true" {
			f.t.Error("initial server request did not require authentication")
		}
		if f.untrusted {
			send(200, map[string]any{"auth": "untrusted"})
			return
		}
		send(200, map[string]any{"auth": "trusted", "api_extensions": f.extensions})
		return
	}
	if r.URL.Query().Get("project") != "test-project" || r.Header.Get("X-Incus-authenticated") != "true" {
		f.t.Error("incorrect project or missing auth header")
		send(400, nil)
		return
	}
	const networkPath = "/1.0/networks/ovn-test"
	if strings.Contains(r.URL.Path, "/load-balancers") && r.Method == f.proxyMethod {
		w.WriteHeader(f.proxyStatus)
		_, _ = fmt.Fprint(w, `{"message":"private proxy diagnostic"}`)
		return
	}
	switch r.URL.Path {
	case networkPath:
		if f.networkHidden {
			send(404, nil)
			return
		}
		send(200, map[string]any{"managed": true, "name": "ovn-test", "project": f.networkProject, "type": "ovn", "config": map[string]string{"ipv4.address": "10.78.0.1/24", "ipv6.address": "2001:db8:45::1/64"}})
	case networkPath + "/load-balancers":
		if r.Method == "GET" {
			if r.URL.Query().Get("recursion") != "1" {
				f.t.Error("expected recursive load balancer list")
			}
			if f.hideNetworkAfterList {
				f.networkHidden = true
			}
			_, _ = fmt.Fprint(w, f.listResponse)
			return
		}
		if r.Method != "POST" {
			send(405, nil)
			return
		}
		var obj api.NetworkLoadBalancer
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			send(400, nil)
			return
		}
		f.posts++
		if f.createFailure != 0 {
			send(f.createFailure, nil)
			return
		}
		f.object = &obj
		f.tag++
		if f.loseResponseFor == http.MethodPost {
			panic(http.ErrAbortHandler) // The write took effect before the connection closed.
		}
		if f.afterCreate != nil {
			send(f.afterCreate(&obj), nil)
			return
		}
		send(201, nil)
	case networkPath + "/forwards/192.0.2.17":
		if r.Method != http.MethodGet {
			f.t.Error("unexpected write to network forward")
		}
		send(f.forwardStatus, map[string]string{"listen_address": f.forwardAddress})
	case networkPath + "/load-balancers/192.0.2.17":
		if r.Method == "GET" {
			f.gets++
			if f.objectResponse != nil {
				send(200, f.objectResponse)
				return
			}
			if f.hideNetworkOnVIPRead {
				f.networkHidden = true
				send(404, nil)
				return
			}
			if f.posts > 0 && f.readAfterCreateFailure != 0 {
				send(f.readAfterCreateFailure, nil)
				return
			}
		}
		if f.object == nil {
			send(404, nil)
			return
		}
		tag := fmt.Sprintf("%q", fmt.Sprint(f.tag))
		switch r.Method {
		case "GET":
			w.Header().Set("ETag", tag)
			send(200, f.object)
		case "PUT":
			if r.Header.Get("If-Match") != tag {
				f.t.Error("missing or stale If-Match")
				send(412, nil)
				return
			}
			if f.staleTag {
				f.tag++
				f.staleTag = false
				send(412, nil)
				return
			}
			f.object.NetworkLoadBalancerPut = api.NetworkLoadBalancerPut{} // PUT replaces the map, unlike JSON decoding into an existing map.
			if err := json.NewDecoder(r.Body).Decode(&f.object.NetworkLoadBalancerPut); err != nil {
				send(400, nil)
				return
			}
			f.puts++
			f.tag++
			if f.loseResponseFor == http.MethodPut {
				panic(http.ErrAbortHandler)
			}
			send(200, nil)
		case "DELETE":
			if f.vanishBeforeDelete {
				f.object = nil
				send(http.StatusNotFound, nil)
				return
			}
			if f.deleteFailure != 0 {
				send(f.deleteFailure, nil)
				return
			}
			f.object = nil
			f.objectResponse = nil
			f.deletes++
			if f.loseResponseFor == http.MethodDelete {
				panic(http.ErrAbortHandler)
			}
			send(200, nil)
		default:
			send(405, nil)
		}
	default:
		f.t.Error("unexpected request path")
		send(404, nil)
	}
}

func testAPI(t *testing.T) (*apiDouble, *httptest.Server, *tls.Config) {
	t.Helper()
	f := &apiDouble{t: t, networkProject: "test-project", extensions: []string{"network", "network_load_balancer"}}
	s := httptest.NewUnstartedServer(f)
	s.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	s.StartTLS()
	t.Cleanup(s.Close)
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	return f, s, &tls.Config{RootCAs: roots, Certificates: s.TLS.Certificates}
}

func testOwner(uid string) ServiceOwner { return ServiceOwner{"deployment", "apps", "web", uid} }

func TestAPILifecycle(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	subnets, err := c.Subnets(ctx)
	if err != nil || subnets[true].String() != "10.78.0.0/24" || subnets[false].String() != "2001:db8:45::/64" {
		t.Fatalf("subnets %v: %v", subnets, err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	rules := Rules{Ports: []api.NetworkLoadBalancerPort{{ListenPort: "80", Protocol: "tcp", TargetBackend: []string{"n1"}}}, Backends: []api.NetworkLoadBalancerBackend{{Name: "n1", TargetPort: "30080", TargetAddress: "10.78.0.2"}}}
	for range 2 {
		if err = c.ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, rules); err != nil {
			t.Fatal(err)
		}
	}
	if f.posts != 1 || f.puts != 1 || f.object.Config[uidKey] != "owner" || f.object.Config[familyKey] != "IPv4" {
		t.Fatal("create was not idempotent or ownership markers missing")
	}
	f.object.Config["user.other"] = "test"
	beforeConflict := testutil.ToFloat64(apiErrors)
	f.staleTag = true
	if err = c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || strings.Contains(err.Error(), "private") || !errors.Is(err, ErrConflict) || c.Unresolved(vip) {
		t.Fatalf("stale ETag classification: %v", err)
	}
	if delta := testutil.ToFloat64(apiErrors) - beforeConflict; delta != 1 {
		t.Fatalf("PUT 412 counted %v failures, want 1", delta)
	}
	if len(f.object.Ports) != 1 {
		t.Fatal("conflicting update overwrote ports")
	}
	if err = c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil {
		t.Fatal(err)
	}
	if f.object.ListenAddress != vip.String() || f.object.Config["user.other"] != "test" || len(f.object.Backends)+len(f.object.Ports) != 0 {
		t.Fatal("disable lost reservation or retained rules")
	}
	if err = c.ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, rules); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.puts != 3 || len(f.object.Ports) != 1 || len(f.object.Backends) != 1 {
		t.Fatal("recovery did not restore original object")
	}
	f.networkProject = "default"
	if err = c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || f.deletes != 0 {
		t.Fatal("cleanup crossed effective project")
	}
	f.networkProject = "test-project"
	f.object.Config[familyKey] = "IPv6"
	if err = c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || f.deletes != 0 {
		t.Fatal("accepted inconsistent family marker")
	}
	f.object.Config[familyKey] = "IPv4"
	if err = c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil || f.deletes != 1 {
		t.Fatalf("delete: %v", err)
	}
}

func TestAPICreateRaceAndForeignOwnership(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	if err = c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}
	before := testutil.ToFloat64(apiErrors)
	f.afterCreate = func(obj *api.NetworkLoadBalancer) int {
		obj.Config[uidKey] = "foreign"
		return http.StatusConflict
	}
	for range 2 {
		if err = c.ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}); !errors.Is(err, ErrConflict) {
			t.Fatalf("foreign: %v", err)
		}
	}
	if err = c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); !errors.Is(err, ErrConflict) {
		t.Fatalf("disable foreign: %v", err)
	}
	if err = c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil {
		t.Fatal(err)
	}
	if delta := testutil.ToFloat64(apiErrors) - before; delta != 1 {
		t.Fatalf("only the POST 409 should count, got %v", delta)
	}
	if f.posts != 1 || f.puts != 0 || f.deletes != 0 || f.object.Config[uidKey] != "foreign" {
		t.Fatal("modified foreign object")
	}
}

func TestRecreatedLegacyVIPRequiresFullIdentity(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f, server, cert := testAPI(t)
			c, err := New(t.Context(), server.URL, "test-project", "ovn-test", cert)
			if err != nil {
				t.Fatal(err)
			}
			f.afterCreate = func(obj *api.NetworkLoadBalancer) int {
				for _, key := range []string{deploymentKey, namespaceKey, nameKey} {
					delete(obj.Config, key)
				}
				return status
			}
			res := Reservation{Owner: testOwner("owner"), VIP: netip.MustParseAddr("192.0.2.17")}
			rules := Rules{Ports: []api.NetworkLoadBalancerPort{{Protocol: "tcp", ListenPort: "80"}}}
			err = c.ensureRules(t.Context(), res, rules)
			if err == nil || f.posts != 1 || f.gets < 2 || f.puts != 0 {
				t.Fatalf("markerless object after POST: err=%v gets=%d posts=%d puts=%d", err, f.gets, f.posts, f.puts)
			}
		})
	}
}

func TestAPIRejectsWrongHostnameAndCA(t *testing.T) {
	_, s, cert := testAPI(t)
	if _, err := New(t.Context(), strings.Replace(s.URL, "127.0.0.1", "localhost", 1), "test-project", "ovn-test", cert); err == nil || err.Error() != "connect to Incus: TLS certificate hostname mismatch" {
		t.Fatalf("unexpected hostname diagnostic: %v", err)
	}
	cert.RootCAs = x509.NewCertPool()
	if _, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert); err == nil || err.Error() != "connect to Incus: untrusted TLS certificate authority" {
		t.Fatalf("unexpected CA diagnostic: %v", err)
	}
}

func TestAPIConnectionDiagnostics(t *testing.T) {
	_, s, cert := testAPI(t)
	c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := c.Subnets(t.Context()); err == nil || err.Error() != "read target network: connection refused" {
		t.Fatalf("unexpected refusal diagnostic: %v", err)
	}

	// Simulate DNS failure at the socket boundary. The request still goes through
	// the SDK and HTTP transport, without consulting the machine's resolver.
	client, err := c.server.GetHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(endpointTransport).Transport()
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.DNSError{Name: "sensitive.internal", Server: "private-resolver", Err: "private DNS response"}
	}
	if _, err := c.Subnets(t.Context()); err == nil || err.Error() != "read target network: DNS lookup failed" {
		t.Fatalf("unexpected DNS diagnostic: %v", err)
	}
}

func TestStartupRequiresReadableTargetNetwork(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		hidden        bool
		want          string
	}{
		{"inaccessible", "test-project", true, "read target network: HTTP 404"},
		{"different effective project", "default", false, "target is not the configured project's managed OVN network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, cert := testAPI(t)
			f.networkProject, f.networkHidden = tc.project, tc.hidden
			c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
			if c != nil || err == nil || err.Error() != tc.want {
				t.Fatalf("unexpected startup result: client=%t error=%v", c != nil, err)
			}
			if f.posts+f.puts+f.deletes != 0 {
				t.Fatal("startup changed a load balancer")
			}
		})
	}
}

func TestAPICreateFailureOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		post, readAfter, gets int
		conflict, uncertain   bool
	}{
		{"forbidden without post-write lookup", 403, 0, 2, false, false},
		{"address occupied outside LB path", 409, 404, 3, true, false},
		{"unreadable after conflict", 409, 403, 3, true, false},
		{"timeout can follow a write", 408, 0, 2, false, true},
		{"server error can follow a write", 500, 0, 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, cert := testAPI(t)
			f.createFailure, f.readAfterCreateFailure = tc.post, tc.readAfter
			c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
			if err != nil {
				t.Fatal(err)
			}
			before := testutil.ToFloat64(apiErrors)
			vip := netip.MustParseAddr("192.0.2.17")
			err = c.ensureRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{})
			if err == nil || strings.Contains(err.Error(), "private") || errors.Is(err, ErrNotFound) {
				t.Fatalf("unexpected create result: %v", err)
			}
			if !tc.conflict && !strings.Contains(err.Error(), fmt.Sprintf("POST: HTTP %d", tc.post)) || tc.readAfter == 403 && !strings.Contains(err.Error(), "HTTP 403") {
				t.Fatalf("missing HTTP failure: %v", err)
			}
			if errors.Is(err, ErrConflict) != tc.conflict || errors.Is(err, ErrUncertain) != tc.uncertain || c.Unresolved(vip) != tc.uncertain {
				t.Fatalf("unexpected POST classification: %v", err)
			}
			want := float64(1) // The rejected or ambiguous POST.
			if tc.readAfter == http.StatusForbidden {
				want++
			} // The independent verification GET.
			if got := testutil.ToFloat64(apiErrors) - before; got != want {
				t.Fatalf("counted %v failed requests, want %v", got, want)
			}
			if f.posts != 1 || f.gets != tc.gets || f.puts != 0 || f.deletes != 0 {
				t.Fatal("unexpected follow-up requests")
			}
		})
	}
}

func TestAPITrustRequiredFromFirstRequest(t *testing.T) {
	f, s, cert := testAPI(t)
	f.untrusted = true
	if c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert); c != nil || err == nil {
		t.Fatalf("accepted untrusted server metadata: %v", err)
	}
	f.untrusted = false
	c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Subnets(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestAPIRequiredExtensions(t *testing.T) {
	for _, tc := range []struct{ present, missing string }{
		{"network", "network_load_balancer"},
		{"network_load_balancer", "network"},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			f, s, cert := testAPI(t)
			f.extensions = []string{tc.present}
			c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
			if c != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q API extension", tc.missing)) {
				t.Fatalf("missing extension diagnosis: %v", err)
			}
		})
	}
}

func TestAPINonIncusErrors(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	// Each proxy response exercises a separate request without inheriting a prior write fence.
	fresh := func() *Client {
		t.Helper()
		c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := fresh()
	vip := netip.MustParseAddr("192.0.2.17")
	check := func(err error, code int) {
		t.Helper()
		if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), fmt.Sprint(code)) || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected proxy failure classification: %v", err)
		}
	}
	f.proxyMethod, f.proxyStatus = "POST", 503
	check(fresh().ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}), 503)
	f.proxyStatus = 200
	check(fresh().ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}), 200)
	if f.object != nil {
		t.Fatal("proxy response created an LB")
	}
	f.proxyStatus = 409
	check(fresh().ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}), 409)
	f.proxyMethod = ""
	rules := Rules{Ports: []api.NetworkLoadBalancerPort{{Protocol: "tcp", ListenPort: "80"}}}
	if err := c.ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, rules); err != nil {
		t.Fatal(err)
	}
	f.proxyMethod, f.proxyStatus = "PUT", 503
	check(c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}), 503)
	f.proxyStatus = 200
	check(c.stopRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}), 200)
	f.proxyMethod, f.proxyStatus = "GET", 404
	check(c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}), 404)
	if f.object == nil || len(f.object.Ports) != 1 || f.deletes != 0 {
		t.Fatal("unexpected mutation on failed operations")
	}
}

func TestAPIReadAfterLostCreateResponse(t *testing.T) {
	f, s, cert := testAPI(t)
	c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	f.loseResponseFor = http.MethodPost
	if err = c.ensureRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		t.Fatalf("lost response: %v", err)
	}
	if err = c.ensureRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}); err != nil || c.UnresolvedOperation(vip) != "POST" || f.posts != 1 || f.puts != 0 || f.object.Config[uidKey] != "owner" {
		t.Fatalf("did not recover the committed create: %v", err)
	}
}

func activeLBForRetry(t *testing.T) (*Client, *apiDouble, netip.Addr, Rules) {
	t.Helper()
	f, server, cert := testAPI(t)
	c, err := New(t.Context(), server.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	rules := Rules{
		Ports:    []api.NetworkLoadBalancerPort{{Protocol: "tcp", ListenPort: "80", TargetBackend: []string{"web"}}},
		Backends: []api.NetworkLoadBalancerBackend{{Name: "web", TargetAddress: "10.78.0.2", TargetPort: "30080"}},
	}
	if err := c.ensureRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}, rules); err != nil {
		t.Fatal(err)
	}
	return c, f, vip, rules
}

func TestAPIRetryAfterLostDisableResponse(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	f.loseResponseFor = http.MethodPut
	if err := c.stopRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		t.Fatalf("expected ambiguous update after losing the acknowledgment, got %v", err)
	}
	reads := f.gets
	if err := c.stopRules(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil || f.gets == reads {
		t.Fatalf("expected retry to confirm the disabled listener, got %v", err)
	}
	if f.object == nil || f.object.Config[uidKey] != "owner" || len(f.object.Ports)+len(f.object.Backends) != 0 || f.puts != 2 {
		t.Fatal("disable retry repeated the write or lost the disabled reservation")
	}
}

func TestAPIRetryAfterLostDeleteResponse(t *testing.T) {
	c, f, vip, rules := activeLBForRetry(t)
	successor := *f.object
	f.loseResponseFor = http.MethodDelete
	if err := c.deleteOwned(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		t.Fatalf("expected ambiguous deletion after losing the acknowledgment, got %v", err)
	}
	if f.object != nil || f.deletes != 1 {
		t.Fatal("deletion did not take effect before losing the response")
	}
	if err := c.ensureRules(t.Context(), Reservation{Owner: testOwner("new-owner"), VIP: vip}, rules); !errors.Is(err, ErrUncertain) || c.UnresolvedOperation(vip) != "DELETE" || f.object != nil {
		t.Fatalf("allowed takeover: %v", err)
	}
	// A different writer has installed a successor before our cleanup retry.
	successor.Config[uidKey] = "new-owner"
	f.object = &successor
	reads := f.gets
	if err := c.deleteOwned(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil || f.gets == reads {
		t.Fatalf("expected retry to confirm foreign ownership, got %v", err)
	}
	if f.object == nil || f.object.Config[uidKey] != "new-owner" || len(f.object.Ports) != 1 || len(f.object.Backends) != 1 || f.deletes != 1 || f.puts != 1 {
		t.Fatal("cleanup retry changed the reassigned VIP")
	}
}

func TestAPIOwnershipAndNetworkDisappearance(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	check := func(uid string, want bool) {
		t.Helper()
		if owned, err := c.OwnsReservation(ctx, Reservation{Owner: testOwner(uid), VIP: vip}); err != nil || owned != want {
			t.Fatalf("ownership for %s: %v %v", uid, owned, err)
		}
	}
	check("owner", false)
	if err := c.ensureRules(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}, Rules{}); err != nil {
		t.Fatal(err)
	}
	check("owner", true)
	check("foreign", false)
	f.hideNetworkOnVIPRead = true
	if err := c.deleteOwned(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || errors.Is(err, ErrNotFound) || f.deletes != 0 {
		t.Fatalf("cleanup accepted inaccessible network: %v", err)
	}
	f.networkHidden = false
	if owned, err := c.OwnsReservation(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); err == nil || owned || errors.Is(err, ErrNotFound) {
		t.Fatalf("ownership accepted inaccessible network: %v %v", owned, err)
	}
}

func TestAPIConfirmForwardAfterCreate500(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		code          int
		conflict      bool
	}{
		{"same VIP", "192.0.2.17", 200, true},
		{"different VIP", "192.0.2.18", 200, false},
		{"absent", "", 404, false},
		{"access denied", "", 403, false},
		{"unavailable", "", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, cert := testAPI(t)
			f.extensions = append(f.extensions, "network_forward")
			f.createFailure = 500
			f.forwardAddress, f.forwardStatus = tc.address, tc.code
			c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
			if err != nil {
				t.Fatal(err)
			}
			vip := netip.MustParseAddr("192.0.2.17")
			old, err := c.ReadVIP(t.Context(), "deployment", vip)
			if err != nil {
				t.Fatal(err)
			}
			next := old.Clone()
			next.Exists = true
			next.Owner = testOwner("owner")
			err = c.Commit(t.Context(), old, next, "")
			if errors.Is(err, ErrConflict) != tc.conflict || errors.Is(err, ErrUncertain) == tc.conflict || c.Unresolved(vip) == tc.conflict {
				t.Fatalf("unexpected snapshot conflict classification: %v", err)
			}
			if tc.conflict {
				if f.posts != 0 {
					t.Fatal("issued POST despite existing forward")
				}
				f.forwardStatus, f.createFailure = 404, 0
				if err = c.Commit(t.Context(), old, next, ""); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAPIOwnershipRequiresConfigObject(t *testing.T) {
	for _, tt := range []struct {
		name, object string
		wantErr      bool
	}{
		{"missing", `{"listen_address":"192.0.2.17"}`, true},
		{"null", `{"listen_address":"192.0.2.17","config":null}`, true},
		{"empty", `{"listen_address":"192.0.2.17","config":{}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, s, cert := testAPI(t)
			ctx := t.Context()
			c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
			if err != nil {
				t.Fatal(err)
			}
			f.objectResponse = json.RawMessage(tt.object)
			f.listResponse = fmt.Sprintf(`{"type":"sync","status_code":200,"metadata":[%s]}`, tt.object)
			vip := netip.MustParseAddr("192.0.2.17")
			if owned, err := c.OwnsReservation(ctx, Reservation{Owner: testOwner("owner"), VIP: vip}); owned || (err != nil) != tt.wantErr {
				t.Errorf("single object: owned=%v, err=%v", owned, err)
			}
			if owned, err := c.OwnedVIPs(ctx, "owner"); len(owned) != 0 || (err != nil) != tt.wantErr {
				t.Errorf("inventory: owned=%v, err=%v", owned, err)
			}
		})
	}
}

func TestAPIOwnedVIPInventory(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	object := func(addr, uid, family string) api.NetworkLoadBalancer {
		return api.NetworkLoadBalancer{
			ListenAddress:          addr,
			NetworkLoadBalancerPut: api.NetworkLoadBalancerPut{Config: api.ConfigMap{uidKey: uid, familyKey: family}},
		}
	}
	objects := []api.NetworkLoadBalancer{
		object("2001:db8::17", "owner", "IPv6"),
		object("192.0.2.81", "foreign", "IPv4"),
		object("192.0.2.82", "", ""),
		object("192.0.2.17", "owner", "IPv4"),
	}
	list := func(objects []api.NetworkLoadBalancer) string {
		b, err := json.Marshal(objects)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"type":"sync","status_code":200,"metadata":%s}`, b)
	}
	f.listResponse = list(objects)
	want := []netip.Addr{netip.MustParseAddr("192.0.2.17"), netip.MustParseAddr("2001:db8::17")}
	got, err := c.OwnedVIPs(ctx, "owner")
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("owned VIPs: got %v, %v", got, err)
	}
	for _, raw := range []string{
		`{"message":"unexpected","metadata":[]}`,
		`{"type":"sync","status_code":400,"metadata":[]}`,
		`{"type":"sync","status_code":200,"metadata":null}`,
		`{"type":"sync","status_code":200,"metadata":[{}]}`,
		list([]api.NetworkLoadBalancer{object("192.0.2.17", "owner", "IPv6")}),
	} {
		f.listResponse = raw
		if _, err := c.OwnedVIPs(ctx, "owner"); err == nil {
			t.Fatal("uncertain inventory classified as complete")
		}
	}
	f.listResponse = list([]api.NetworkLoadBalancer{})
	if got, err := c.OwnedVIPs(ctx, "owner"); err != nil || len(got) != 0 {
		t.Fatalf("empty list: %v %v", got, err)
	}
	f.hideNetworkAfterList = true
	if _, err := c.OwnedVIPs(ctx, "owner"); err == nil {
		t.Fatal("accepted inventory after network became inaccessible")
	}
}

func observationConfig(t *testing.T, owner ServiceOwner) []byte {
	t.Helper()
	config, err := json.Marshal(api.ConfigMap{uidKey: owner.UID, nameKey: owner.Name, namespaceKey: owner.Namespace, deploymentKey: owner.DeploymentUID, familyKey: "IPv4"})
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestPeriodicInventoryIsSharedAndNeverAuthorizesCleanup(t *testing.T) {
	f, s, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	first, second := testOwner("first"), testOwner("second")
	second.Namespace = "team-b"
	f.listResponse = fmt.Sprintf(`{"type":"sync","status_code":200,"metadata":[{"listen_address":"192.0.2.17","config":%s},{"listen_address":"192.0.2.18","config":%s}]}`, observationConfig(t, first), observationConfig(t, second))
	reservations, err := c.Reservations(ctx, first.DeploymentUID)
	want := []Reservation{{Owner: first, VIP: netip.MustParseAddr("192.0.2.17")}, {Owner: second, VIP: netip.MustParseAddr("192.0.2.18")}}
	if err != nil || !slices.Equal(reservations, want) {
		t.Fatalf("deployment inventory: %v %v", reservations, err)
	}
	got, err := c.ObservedReservations(ctx, first)
	if err != nil || !slices.Equal(got, []netip.Addr{netip.MustParseAddr("192.0.2.17")}) {
		t.Fatalf("first observation: %v %v", got, err)
	}
	f.listResponse = `{"message":"unavailable"}`
	got, err = c.ObservedReservations(ctx, second)
	if err != nil || !slices.Equal(got, []netip.Addr{netip.MustParseAddr("192.0.2.18")}) {
		t.Fatalf("second Service did not reuse the snapshot: %v %v", got, err)
	}
	if _, err := c.OwnedVIPs(ctx, "first"); err == nil {
		t.Fatal("recovery accepted stale ownership evidence")
	}
	c.refreshAfter = time.Time{}
	if _, err := c.ObservedReservations(ctx, first); err == nil {
		t.Fatal("expired snapshot did not refresh")
	}
}

func TestClosedReservationAndScopedCleanup(t *testing.T) {
	f, s, cert := testAPI(t)
	c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	owner := testOwner("service-uid")
	rules := Rules{Ports: []api.NetworkLoadBalancerPort{{Protocol: "tcp", ListenPort: "80"}}}
	f.loseResponseFor = http.MethodPost
	if err := c.ensureRules(t.Context(), Reservation{Owner: owner, VIP: vip}, rules); err == nil {
		t.Fatal("expected ambiguous submission")
	}
	if f.object == nil || len(f.object.Ports)+len(f.object.Backends) != 0 || reservationOwner(f.object.Config) != owner {
		t.Fatal("reservation must be closed with full identity")
	}
	objects, err := json.Marshal([]api.NetworkLoadBalancer{*f.object})
	if err != nil {
		t.Fatal(err)
	}
	f.listResponse = fmt.Sprintf(`{"type":"sync","status_code":200,"metadata":%s}`, objects)
	reservations, err := c.Reservations(t.Context(), owner.DeploymentUID)
	if err != nil || len(reservations) != 1 {
		t.Fatalf("inventory: %v %v", reservations, err)
	}
	for _, key := range []string{deploymentKey, namespaceKey, nameKey, uidKey} {
		previous := f.object.Config[key]
		f.object.Config[key] = ""
		// An incomplete owner is not a verified successor.
		if err := c.deleteOwned(t.Context(), reservations[0]); err == nil || errors.Is(err, ErrUncertain) || f.deletes != 0 {
			t.Fatalf("marker change %s: %v", key, err)
		}
		f.object.Config[key] = previous
	}
	if err := c.deleteOwned(t.Context(), reservations[0]); !errors.Is(err, ErrUncertain) || f.deletes != 0 {
		t.Fatal("lost POST must prevent deletion", err)
	}
	// Exercise normal scoped cleanup on a separate, acknowledged reservation.
	verified, other, ip, _ := activeLBForRetry(t)
	if err := verified.deleteOwned(t.Context(), Reservation{Owner: testOwner("owner"), VIP: ip}); err != nil || other.deletes != 1 {
		t.Fatalf("delete unchanged scoped reservation: %v", err)
	}
}
