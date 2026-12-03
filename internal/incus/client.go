// Package incus manages controller-owned load balancers on one configured OVN network.
package incus

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"syscall"
	"time"

	sdk "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

const (
	uidKey        = "user.incus-lb-controller.uid"
	familyKey     = "user.incus-lb-controller.family"
	deploymentKey = "user.incus-lb-controller.deployment-namespace-uid"
	namespaceKey  = "user.incus-lb-controller.service-namespace"
	nameKey       = "user.incus-lb-controller.service-name"
)

var (
	ErrConflict = errors.New("VIP conflicts with another use")
	ErrNotFound = errors.New("VIP does not exist")
)

type ServiceOwner struct {
	DeploymentUID, Namespace, Name, UID string
}

type Reservation struct {
	Owner ServiceOwner
	VIP   netip.Addr
	// AllowUnmarked applies only to addresses recorded by a pre-scope Service binding.
	AllowUnmarked bool
}

type Rules struct {
	Ports    []api.NetworkLoadBalancerPort
	Backends []api.NetworkLoadBalancerBackend
}

type Client struct {
	server            *sdk.ProtocolIncus
	project, network  string
	inventoryMu       sync.Mutex
	observed          map[string][]netip.Addr
	scopedObservation map[ServiceOwner][]netip.Addr
	refreshAfter      time.Time
	observationErr    error
}

// endpointTransport ensures a redirect cannot forward requests to another server.
type endpointTransport struct {
	base *http.Transport
	host string
}

// The SDK requires both RoundTrip and access to the underlying transport.
func (t endpointTransport) Transport() *http.Transport { return t.base }
func (t endpointTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != t.host {
		return nil, errors.New("unexpected Incus endpoint")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if success && req.Method == http.MethodGet {
		return resp, nil
	}
	defer resp.Body.Close()
	// Synchronous write acknowledgments have empty metadata. Validate both
	// success and error envelopes before the SDK can interpret arbitrary JSON.
	const maxAckBody = 64 << 10
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAckBody+1))
	var envelope api.Response
	if readErr == nil && len(body) <= maxAckBody && json.Unmarshal(body, &envelope) == nil {
		if success && envelope.Type == api.SyncResponse && envelope.StatusCode == int(api.Success) {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		if !success && envelope.Type == api.ErrorResponse && envelope.Code == resp.StatusCode {
			return nil, api.StatusErrorf(resp.StatusCode, "Incus request rejected")
		}
	}
	return nil, unexpectedHTTPStatus(resp.StatusCode)
}

type unexpectedHTTPStatus int

func (s unexpectedHTTPStatus) Error() string { return fmt.Sprintf("unexpected HTTP %d response", s) }

func New(ctx context.Context, endpoint, project, network string, tlsConfig *tls.Config) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || project == "" || network == "" {
		return nil, errors.New("invalid Incus endpoint, project or network")
	}
	if tlsConfig == nil || tlsConfig.RootCAs == nil || len(tlsConfig.Certificates) == 0 || tlsConfig.InsecureSkipVerify {
		return nil, errors.New("Incus requires a client certificate and trusted CA")
	}
	verifiedTLS := tlsConfig.Clone()
	verifiedTLS.ServerName = u.Hostname()
	server, err := sdk.ConnectIncusWithContext(ctx, endpoint, &sdk.ConnectionArgs{
		UserAgent:     "incus-lb-controller",
		SkipGetEvents: true,
		SkipGetServer: true,
		HTTPClient:    &http.Client{Timeout: 30 * time.Second},
		TransportWrapper: func(t *http.Transport) sdk.HTTPTransporter {
			t.TLSClientConfig = verifiedTLS
			t.DialTLSContext = nil // Use net/http's standard TLS handshake, with the configured hostname.
			return endpointTransport{t, u.Host}
		},
	})
	if err != nil {
		return nil, requestError("connect to Incus", err)
	}
	server.RequireAuthenticated(true)
	info, _, err := server.GetServer()
	if err != nil {
		return nil, requestError("connect to Incus", err)
	}
	if info.Auth != "trusted" {
		return nil, errors.New("connect to Incus: client certificate is not trusted")
	}
	for _, extension := range []string{"network", "network_load_balancer"} {
		if !slices.Contains(info.APIExtensions, extension) {
			return nil, fmt.Errorf("connect to Incus: missing required %q API extension", extension)
		}
	}
	// The SDK's concrete client exposes per-request context on its project-scoped copy.
	scoped := server.UseProject(project).(*sdk.ProtocolIncus)
	c := &Client{server: scoped, project: project, network: network}
	if _, err := c.target(scoped); err != nil {
		return nil, err
	}
	return c, nil
}

// Do not expose server response bodies or request credentials in Events.
func requestError(op string, err error) error {
	if code, ok := api.StatusErrorMatch(err); ok {
		return fmt.Errorf("%s: HTTP %d", op, code)
	}
	if status, ok := errors.AsType[unexpectedHTTPStatus](err); ok {
		return fmt.Errorf("%s: %w", op, status)
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", op, context.DeadlineExceeded)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return fmt.Errorf("%s: untrusted TLS certificate authority", op)
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return fmt.Errorf("%s: TLS certificate hostname mismatch", op)
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return fmt.Errorf("%s: DNS lookup failed", op)
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%s: connection refused", op)
	}
	return fmt.Errorf("%s: connection or protocol failure", op)
}

func (c *Client) target(server sdk.InstanceServer) (*api.Network, error) {
	n, _, err := server.GetNetwork(c.network)
	if err != nil {
		return nil, requestError("read target network", err)
	}
	if n.Type != "ovn" || !n.Managed || n.Project != c.project || n.Name != c.network {
		return nil, errors.New("target is not the configured project's managed OVN network")
	}
	return n, nil
}

// Subnets returns the observed business subnet per family, keyed by Is4().
func (c *Client) Subnets(ctx context.Context) (map[bool]netip.Prefix, error) {
	n, err := c.target(c.server.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	result := map[bool]netip.Prefix{}
	for v4, key := range map[bool]string{true: "ipv4.address", false: "ipv6.address"} {
		raw := n.Config[key]
		if raw == "" || raw == "none" {
			continue
		}
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Addr().Is4() != v4 || p.Addr().Is4In6() {
			return nil, fmt.Errorf("invalid OVN %s subnet", key)
		}
		result[v4] = p.Masked()
	}
	if len(result) == 0 {
		return nil, errors.New("no configured OVN business subnets")
	}
	return result, nil
}

func family(vip netip.Addr) string {
	if vip.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

func (c *Client) readOwned(server sdk.InstanceServer, uid string, vip netip.Addr) (*api.NetworkLoadBalancer, string, error) {
	if uid == "" || !vip.IsValid() || vip.Is4In6() || vip.Zone() != "" {
		return nil, "", errors.New("invalid VIP or Service UID")
	}
	lb, tag, err := server.GetNetworkLoadBalancer(c.network, vip.String())
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		// Incus also hides inaccessible networks behind a 404. Check the
		// parent again before releasing this reservation or its finalizer.
		if _, targetErr := c.target(server); targetErr != nil {
			return nil, "", targetErr
		}
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", requestError("read load balancer", err)
	}
	listen, err := netip.ParseAddr(lb.ListenAddress)
	if err != nil || listen != vip {
		return nil, "", errors.New("unexpected Incus listen address")
	}
	if lb.Config == nil {
		return nil, "", errors.New("missing Incus load balancer config")
	}
	if lb.Config[uidKey] != uid {
		return nil, "", ErrConflict
	}
	if lb.Config[familyKey] != family(vip) {
		return nil, "", errors.New("inconsistent address family on owned load balancer")
	}
	return lb, tag, nil
}

// readIdentity verifies the optional reservation markers on the same read that
// provides the object and ETag for the following operation.
func (c *Client) readIdentity(server sdk.InstanceServer, uid string, vip netip.Addr, expected *Reservation) (*api.NetworkLoadBalancer, string, error) {
	lb, etag, err := c.readOwned(server, uid, vip)
	if err != nil || expected == nil {
		return lb, etag, err
	}
	current := reservationOwner(lb)
	if expected.AllowUnmarked {
		_, deployment := lb.Config[deploymentKey]
		_, namespace := lb.Config[namespaceKey]
		_, name := lb.Config[nameKey]
		if !deployment && !namespace && !name {
			return lb, etag, nil
		}
	}
	if current.DeploymentUID == "" || current.Namespace == "" || current.Name == "" {
		return nil, "", errors.New("incomplete Service reservation identity")
	}
	if current != expected.Owner {
		return nil, "", ErrConflict
	}
	return lb, etag, nil
}

// Owns reports whether the configured network contains this Service's VIP.
func (c *Client) Owns(ctx context.Context, uid string, vip netip.Addr) (bool, error) {
	return c.owns(ctx, uid, vip, nil)
}

func (c *Client) OwnsReservation(ctx context.Context, res Reservation) (bool, error) {
	if res.Owner.DeploymentUID == "" || res.Owner.Namespace == "" || res.Owner.Name == "" {
		return false, errors.New("missing reservation scope")
	}
	return c.owns(ctx, res.Owner.UID, res.VIP, &res)
}

func (c *Client) owns(ctx context.Context, uid string, vip netip.Addr, expected *Reservation) (bool, error) {
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return false, err
	}
	_, _, err := c.readIdentity(server, uid, vip, expected)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return false, nil
	}
	return err == nil, err
}

// OwnedVIPs returns a complete inventory for this UID on the configured network.
// Recovery and finalization require an explicit array, including for an empty result.
func (c *Client) OwnedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	if uid == "" {
		return nil, errors.New("missing Service UID")
	}
	c.inventoryMu.Lock()
	defer c.inventoryMu.Unlock()
	objects, err := c.listLoadBalancers(ctx)
	if err != nil {
		return nil, err
	}
	var owned []netip.Addr
	for _, lb := range objects {
		if lb.Config[uidKey] != uid {
			continue
		}
		addr := netip.MustParseAddr(lb.ListenAddress) // Validated by listLoadBalancers.
		if lb.Config[familyKey] != family(addr) {
			return nil, errors.New("inconsistent address family on owned load balancer")
		}
		owned = append(owned, addr)
	}
	slices.SortFunc(owned, netip.Addr.Compare)
	if c.observed != nil {
		c.observed[uid] = owned
	}
	return owned, nil
}

// ObservedVIPs shares a periodic network snapshot across Services. It only
// signals when recovery needs a fresh OwnedVIPs read.
func (c *Client) ObservedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	c.inventoryMu.Lock()
	defer c.inventoryMu.Unlock()
	c.refreshObservation(ctx)
	return c.observed[uid], c.observationErr
}

func (c *Client) ObservedReservations(ctx context.Context, owner ServiceOwner) ([]netip.Addr, error) {
	c.inventoryMu.Lock()
	defer c.inventoryMu.Unlock()
	c.refreshObservation(ctx)
	return c.scopedObservation[owner], c.observationErr
}

func (c *Client) refreshObservation(ctx context.Context) {
	if time.Now().Before(c.refreshAfter) {
		return
	}
	objects, err := c.listLoadBalancers(ctx)
	c.observationErr = err
	c.refreshAfter = time.Now().Add(time.Minute)
	c.observed, c.scopedObservation = nil, nil
	if err != nil {
		return
	}
	c.observed = make(map[string][]netip.Addr)
	c.scopedObservation = make(map[ServiceOwner][]netip.Addr)
	for _, lb := range objects {
		owner := reservationOwner(&lb)
		if owner.UID == "" {
			continue
		}
		addr := netip.MustParseAddr(lb.ListenAddress)
		c.observed[owner.UID] = append(c.observed[owner.UID], addr)
		if owner.DeploymentUID != "" && owner.Namespace != "" && owner.Name != "" && lb.Config[familyKey] == family(addr) {
			c.scopedObservation[owner] = append(c.scopedObservation[owner], addr)
		}
	}
}

func (c *Client) listLoadBalancers(ctx context.Context) ([]api.NetworkLoadBalancer, error) {
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return nil, err
	}
	// The typed list API omits the envelope and cannot distinguish null from
	// an empty inventory. RawQuery requires the project to be explicit.
	path := api.NewURL().Path("1.0", "networks", c.network, "load-balancers").
		WithQuery("project", c.project).WithQuery("recursion", "1")
	resp, _, err := server.RawQuery(http.MethodGet, path.String(), nil, "")
	if err != nil {
		return nil, requestError("list load balancers", err)
	}
	var objects []api.NetworkLoadBalancer
	if resp.Type != api.SyncResponse || resp.StatusCode != int(api.Success) || json.Unmarshal(resp.Metadata, &objects) != nil || objects == nil {
		return nil, errors.New("invalid Incus load balancer inventory")
	}
	if _, err := c.target(server); err != nil {
		return nil, err
	}
	for _, lb := range objects {
		addr, err := netip.ParseAddr(lb.ListenAddress)
		if err != nil || addr.Is4In6() || addr.Zone() != "" {
			return nil, errors.New("invalid listen address in Incus load balancer inventory")
		}
		if lb.Config == nil {
			return nil, errors.New("missing config in Incus load balancer inventory")
		}
	}
	return objects, nil
}

func (c *Client) Ensure(ctx context.Context, owner ServiceOwner, vip netip.Addr, rules Rules) error {
	return c.ensure(ctx, owner, vip, rules, nil)
}

func (c *Client) EnsureReservation(ctx context.Context, res Reservation, rules Rules) error {
	return c.ensure(ctx, res.Owner, res.VIP, rules, &res)
}

func (c *Client) ensure(ctx context.Context, owner ServiceOwner, vip netip.Addr, rules Rules, expected *Reservation) error {
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" {
		return errors.New("missing Service ownership scope")
	}
	uid := owner.UID
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	lb, etag, err := c.readIdentity(server, uid, vip, expected)
	if errors.Is(err, ErrNotFound) {
		post := api.NetworkLoadBalancersPost{ListenAddress: vip.String(), NetworkLoadBalancerPut: api.NetworkLoadBalancerPut{
			Config: api.ConfigMap{uidKey: uid, familyKey: family(vip), deploymentKey: owner.DeploymentUID, namespaceKey: owner.Namespace, nameKey: owner.Name},
		}}
		// This POST creates a fully marked reservation. Neither success nor a
		// rejected create authorizes a newly appeared markerless object.
		if expected != nil {
			expected = &Reservation{Owner: owner, VIP: vip}
		}
		err = server.CreateNetworkLoadBalancer(c.network, post)
		if err == nil {
			// A delayed reservation can survive a cancelled request. Begin forwarding only after a fresh ownership read.
			lb, etag, err = c.readIdentity(server, uid, vip, expected)
			if err != nil {
				return err
			}
			return c.update(server, lb, etag, rules)
		}
		createErr := requestError("create load balancer", err)
		if api.StatusErrorCheck(err, http.StatusInternalServerError) && server.HasExtension("network_forward") {
			// OVN reports an overlap with a same-network forward as HTTP 500.
			// Only a positively identified forward proves a conflict. For a
			// negative or failed lookup the original POST remains ambiguous.
			forward, _, lookupErr := server.GetNetworkForward(c.network, vip.String())
			if lookupErr == nil {
				if addr, parseErr := netip.ParseAddr(forward.ListenAddress); parseErr == nil && addr == vip {
					if _, targetErr := c.target(server); targetErr != nil {
						return errors.Join(createErr, targetErr)
					}
					return errors.Join(createErr, ErrConflict)
				}
			}
		}
		status, rejected := api.StatusErrorMatch(err, http.StatusBadRequest, http.StatusUnauthorized,
			http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusConflict,
			http.StatusPreconditionFailed, http.StatusUnprocessableEntity)
		if !rejected {
			// A timeout or server error can arrive after the create has taken effect.
			return createErr
		}
		// Confirm the current state after rejection. An earlier GET cannot establish
		// absence when another writer may have claimed the VIP in the meantime.
		lb, etag, err = c.readIdentity(server, uid, vip, expected)
		if err != nil {
			if status == http.StatusConflict && errors.Is(err, ErrNotFound) {
				// A forward or another network can occupy a VIP without an LB at this path.
				return errors.Join(createErr, ErrConflict, ErrNotFound)
			}
			return errors.Join(createErr, err)
		}
	}
	if err != nil {
		return err
	}
	return c.update(server, lb, etag, rules)
}

func (c *Client) DisableReservation(ctx context.Context, res Reservation) error {
	return c.UpdateReservation(ctx, res, Rules{})
}

func (c *Client) UpdateReservation(ctx context.Context, res Reservation, rules Rules) error {
	if res.Owner.DeploymentUID == "" || res.Owner.Namespace == "" || res.Owner.Name == "" {
		return errors.New("missing reservation scope")
	}
	return c.updateOwned(ctx, res.Owner.UID, res.VIP, &res, rules)
}

func (c *Client) Disable(ctx context.Context, uid string, vip netip.Addr) error {
	return c.UpdateOwned(ctx, uid, vip, Rules{})
}

// UpdateOwned never creates a missing address while maintaining an old listener.
func (c *Client) UpdateOwned(ctx context.Context, uid string, vip netip.Addr, rules Rules) error {
	return c.updateOwned(ctx, uid, vip, nil, rules)
}

func (c *Client) updateOwned(ctx context.Context, uid string, vip netip.Addr, expected *Reservation, rules Rules) error {
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	lb, etag, err := c.readIdentity(server, uid, vip, expected)
	if err != nil {
		return err
	}
	return c.update(server, lb, etag, rules)
}

func (c *Client) update(server sdk.InstanceServer, lb *api.NetworkLoadBalancer, etag string, rules Rules) error {
	samePorts := slices.EqualFunc(lb.Ports, rules.Ports, func(a, b api.NetworkLoadBalancerPort) bool {
		return a.Protocol == b.Protocol && a.Description == b.Description && a.ListenPort == b.ListenPort && slices.Equal(a.TargetBackend, b.TargetBackend)
	})
	if samePorts && slices.Equal(lb.Backends, rules.Backends) {
		return nil
	}
	if etag == "" {
		return errors.New("missing Incus load balancer ETag")
	}
	put := lb.Writable()
	put.Ports, put.Backends = rules.Ports, rules.Backends
	if err := server.UpdateNetworkLoadBalancer(c.network, lb.ListenAddress, put, etag); err != nil {
		return requestError("update load balancer", err)
	}
	return nil
}

func reservationOwner(lb *api.NetworkLoadBalancer) ServiceOwner {
	return ServiceOwner{DeploymentUID: lb.Config[deploymentKey], Namespace: lb.Config[namespaceKey], Name: lb.Config[nameKey], UID: lb.Config[uidKey]}
}

// Reservations returns only objects carrying the deployment's durable Service identity.
func (c *Client) Reservations(ctx context.Context, deploymentUID, namespace string) ([]Reservation, error) {
	if deploymentUID == "" || namespace == "" {
		return nil, errors.New("missing reservation scope")
	}
	objects, err := c.listLoadBalancers(ctx)
	if err != nil {
		return nil, err
	}
	var result []Reservation
	for _, lb := range objects {
		owner := reservationOwner(&lb)
		if owner.DeploymentUID != deploymentUID || owner.Namespace != namespace || owner.UID == "" || owner.Name == "" {
			continue
		}
		addr := netip.MustParseAddr(lb.ListenAddress)
		if lb.Config[familyKey] != family(addr) {
			continue
		}
		result = append(result, Reservation{Owner: owner, VIP: addr})
	}
	return result, nil
}

func (c *Client) DeleteReservation(ctx context.Context, res Reservation) error {
	if res.Owner.DeploymentUID == "" || res.Owner.Name == "" || res.Owner.Namespace == "" {
		return errors.New("missing reservation scope")
	}
	return c.delete(ctx, res.Owner.UID, res.VIP, &res)
}

func (c *Client) Delete(ctx context.Context, uid string, vip netip.Addr) error {
	return c.delete(ctx, uid, vip, nil)
}

func (c *Client) delete(ctx context.Context, uid string, vip netip.Addr, expected *Reservation) error {
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	_, _, err := c.readIdentity(server, uid, vip, expected)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = server.DeleteNetworkLoadBalancer(c.network, vip.String()); err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return requestError("delete load balancer", err)
	}
	_, _, err = c.readIdentity(server, uid, vip, expected)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("owned load balancer still present after deletion")
}
