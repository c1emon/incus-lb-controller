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
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

// A synchronous API double exercises SDK routing, response parsing and If-Match.
type apiDouble struct {
	t                      *testing.T
	networkProject         string
	object                 *api.NetworkLoadBalancer
	tag                    int
	puts, posts, deletes   int
	replaceOnCreate        bool
	staleTag               bool
	createFailure          int
	readAfterCreateFailure int
	gets                   int
	untrusted              bool
	extensions             []string
	loseCreateResponse     bool
	proxyMethod            string
	proxyStatus            int
	hideNetworkOnVIPRead   bool
	networkHidden          bool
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
		if f.loseCreateResponse {
			panic(http.ErrAbortHandler) // The write took effect before the connection closed.
		}
		if f.replaceOnCreate {
			obj.Config[uidKey] = "foreign"
			send(409, nil)
			return
		}
		send(200, nil)
	case networkPath + "/load-balancers/192.0.2.17":
		if r.Method == "GET" {
			f.gets++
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
			if err := json.NewDecoder(r.Body).Decode(&f.object.NetworkLoadBalancerPut); err != nil {
				send(400, nil)
				return
			}
			f.puts++
			f.tag++
			send(200, nil)
		case "DELETE":
			f.object = nil
			f.deletes++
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
		if err = c.Ensure(ctx, "owner", vip, rules); err != nil {
			t.Fatal(err)
		}
	}
	if f.posts != 1 || f.puts != 0 || f.object.Config[uidKey] != "owner" || f.object.Config[familyKey] != "IPv4" {
		t.Fatal("create was not idempotent or ownership markers missing")
	}
	f.object.Config["user.other"] = "test"
	f.staleTag = true
	if err = c.Disable(ctx, "owner", vip); err == nil || strings.Contains(err.Error(), "private") || errors.Is(err, ErrConflict) {
		t.Fatalf("stale ETag classification: %v", err)
	}
	if len(f.object.Ports) != 1 {
		t.Fatal("conflicting update overwrote ports")
	}
	if err = c.Disable(ctx, "owner", vip); err != nil {
		t.Fatal(err)
	}
	if f.object.ListenAddress != vip.String() || f.object.Config["user.other"] != "test" || len(f.object.Backends)+len(f.object.Ports) != 0 {
		t.Fatal("disable lost reservation or retained rules")
	}
	if err = c.Ensure(ctx, "owner", vip, rules); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.puts != 2 || len(f.object.Ports) != 1 || len(f.object.Backends) != 1 {
		t.Fatal("recovery did not restore original object")
	}
	f.networkProject = "default"
	if err = c.Delete(ctx, "owner", vip); err == nil || f.deletes != 0 {
		t.Fatal("cleanup crossed effective project")
	}
	f.networkProject = "test-project"
	f.object.Config[familyKey] = "IPv6"
	if err = c.Delete(ctx, "owner", vip); err == nil || f.deletes != 0 {
		t.Fatal("accepted inconsistent family marker")
	}
	f.object.Config[familyKey] = "IPv4"
	if err = c.Delete(ctx, "owner", vip); err != nil || f.deletes != 1 {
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
	if err = c.Disable(ctx, "owner", vip); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}
	f.replaceOnCreate = true
	for range 2 {
		if err = c.Ensure(ctx, "owner", vip, Rules{}); !errors.Is(err, ErrConflict) {
			t.Fatalf("foreign: %v", err)
		}
	}
	if err = c.Disable(ctx, "owner", vip); !errors.Is(err, ErrConflict) {
		t.Fatalf("disable foreign: %v", err)
	}
	if err = c.Delete(ctx, "owner", vip); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.puts != 0 || f.deletes != 0 || f.object.Config[uidKey] != "foreign" {
		t.Fatal("modified foreign object")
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

func TestAPICreateFailureOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		post, readAfter, gets int
		notFound, conflict    bool
	}{
		{"forbidden and confirmed absent", 403, 404, 2, true, false},
		{"address occupied outside LB path", 409, 404, 2, true, true},
		{"unreadable after rejection", 403, 503, 2, false, false},
		{"unreadable after conflict", 409, 403, 2, false, false},
		{"timeout can follow a write", 408, 0, 1, false, false},
		{"server error can follow a write", 500, 0, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, cert := testAPI(t)
			f.createFailure, f.readAfterCreateFailure = tc.post, tc.readAfter
			c, err := New(t.Context(), s.URL, "test-project", "ovn-test", cert)
			if err != nil {
				t.Fatal(err)
			}
			err = c.Ensure(t.Context(), "owner", netip.MustParseAddr("192.0.2.17"), Rules{})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("create load balancer: HTTP %d", tc.post)) ||
				strings.Contains(err.Error(), "private") || errors.Is(err, ErrNotFound) != tc.notFound || errors.Is(err, ErrConflict) != tc.conflict {
				t.Fatalf("unexpected create result: %v", err)
			}
			if f.gets != tc.gets || f.puts != 0 || f.deletes != 0 {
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
	c, err := New(ctx, s.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	vip := netip.MustParseAddr("192.0.2.17")
	check := func(err error, code int) {
		t.Helper()
		if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), fmt.Sprint(code)) || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected proxy failure classification: %v", err)
		}
	}
	f.proxyMethod, f.proxyStatus = "POST", 503
	check(c.Ensure(ctx, "owner", vip, Rules{}), 503)
	f.proxyStatus = 409
	check(c.Ensure(ctx, "owner", vip, Rules{}), 409)
	f.proxyMethod = ""
	rules := Rules{Ports: []api.NetworkLoadBalancerPort{{Protocol: "tcp", ListenPort: "80"}}}
	if err := c.Ensure(ctx, "owner", vip, rules); err != nil {
		t.Fatal(err)
	}
	f.proxyMethod, f.proxyStatus = "PUT", 503
	check(c.Disable(ctx, "owner", vip), 503)
	f.proxyMethod, f.proxyStatus = "GET", 404
	check(c.Delete(ctx, "owner", vip), 404)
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
	f.loseCreateResponse = true
	if err = c.Ensure(t.Context(), "owner", vip, Rules{}); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		t.Fatalf("lost response: %v", err)
	}
	if err = c.Ensure(t.Context(), "owner", vip, Rules{}); err != nil || f.posts != 1 || f.puts != 0 || f.object.Config[uidKey] != "owner" {
		t.Fatalf("did not recover the committed create: %v", err)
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
		if owned, err := c.Owns(ctx, uid, vip); err != nil || owned != want {
			t.Fatalf("ownership for %s: %v %v", uid, owned, err)
		}
	}
	check("owner", false)
	if err := c.Ensure(ctx, "owner", vip, Rules{}); err != nil {
		t.Fatal(err)
	}
	check("owner", true)
	check("foreign", false)
	f.hideNetworkOnVIPRead = true
	if err := c.Delete(ctx, "owner", vip); err == nil || errors.Is(err, ErrNotFound) || f.deletes != 0 {
		t.Fatalf("cleanup accepted inaccessible network: %v", err)
	}
	f.networkHidden = false
	if owned, err := c.Owns(ctx, "owner", vip); err == nil || owned || errors.Is(err, ErrNotFound) {
		t.Fatalf("ownership accepted inaccessible network: %v %v", owned, err)
	}
}
