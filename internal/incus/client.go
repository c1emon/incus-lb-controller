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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	uidKey        = "user.incus-lb.clemon.icu.uid"
	familyKey     = "user.incus-lb.clemon.icu.family"
	deploymentKey = "user.incus-lb.clemon.icu.deployment-namespace-uid"
	namespaceKey  = "user.incus-lb.clemon.icu.service-namespace"
	nameKey       = "user.incus-lb.clemon.icu.service-name"
)

var apiErrors = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "incus_lb_controller_incus_api_errors_total",
	Help: "Number of failed Incus API requests.",
})

func init() { metrics.Registry.MustRegister(apiErrors) }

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
	unresolved        sync.Map // VIP -> operation, never cleared by an observation
	server            *sdk.ProtocolIncus
	project, network  string
	inventoryMu       sync.Mutex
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
		return nil, formatRequestError("connect to Incus", err)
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

// Count at the SDK request boundary after operation-specific expected outcomes.
func requestError(op string, err error) error {
	recordRequestFailure(err)
	return formatRequestError(op, err)
}

func recordRequestFailure(err error) {
	if !errors.Is(err, context.Canceled) {
		apiErrors.Inc()
	}
}

// Do not expose server response bodies or request credentials in Events.
func formatRequestError(op string, err error) error {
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
	if n.Config == nil {
		return nil, errors.New("missing OVN network config")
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
	return result, nil
}

func family(vip netip.Addr) string {
	if vip.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

type reservationReadMode bool

const (
	probeReservation   reservationReadMode = false // A confirmed absence answers an existence/cleanup check.
	requireReservation reservationReadMode = true  // A confirmed absence fails the requested operation.
)

// Inventory and DELETE only require identity. Defer rule decoding until
// comparison so a malformed listener cannot mask the owner of a reservation.
type lbIdentity struct {
	ListenAddress string        `json:"listen_address"`
	Config        api.ConfigMap `json:"config"`
}

type reservationSnapshot struct {
	lbIdentity
	Description string          `json:"description"`
	Ports       json.RawMessage `json:"ports"`
	Backends    json.RawMessage `json:"backends"`
}

func (c *Client) readReservation(server sdk.InstanceServer, res Reservation, mode reservationReadMode) (*reservationSnapshot, string, error) {
	uid, vip := res.Owner.UID, res.VIP
	if uid == "" || !vip.IsValid() || vip.Is4In6() || vip.Zone() != "" {
		return nil, "", errors.New("invalid VIP or Service UID")
	}
	lb, tag, err := c.readVIP(server, vip, mode)
	if err != nil {
		return nil, "", err
	}
	if lb.Config[uidKey] != uid {
		return nil, "", ErrConflict
	}
	current := reservationOwner(lb.Config)
	if current.DeploymentUID == "" || current.Namespace == "" || current.Name == "" || lb.Config[familyKey] != family(vip) {
		return nil, "", errors.New("incomplete Service reservation identity")
	}
	if current != res.Owner {
		return nil, "", ErrConflict
	}
	if _, err := decodeMarks(lb.Config); err != nil {
		return nil, "", err
	}
	return lb, tag, nil
}
func (c *Client) readVIP(server sdk.InstanceServer, vip netip.Addr, mode reservationReadMode) (*reservationSnapshot, string, error) {
	path := api.NewURL().Path("1.0", "networks", c.network, "load-balancers", vip.String()).WithQuery("project", c.project)
	resp, tag, err := server.RawQuery(http.MethodGet, path.String(), nil, "")
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		// Incus also hides inaccessible networks behind a 404. Check the
		// parent again before releasing this reservation or its finalizer.
		_, targetErr := c.target(server)
		if targetErr != nil || mode == requireReservation {
			recordRequestFailure(err)
		}
		if targetErr != nil {
			return nil, "", targetErr
		}
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", requestError("read load balancer", err)
	}
	lb := new(reservationSnapshot)
	if resp.Type != api.SyncResponse || resp.StatusCode != int(api.Success) || json.Unmarshal(resp.Metadata, lb) != nil {
		apiErrors.Inc()
		return nil, "", errors.New("invalid Incus load balancer response")
	}
	listen, err := netip.ParseAddr(lb.ListenAddress)
	if err != nil || listen != vip {
		return nil, "", errors.New("unexpected Incus listen address")
	}
	if lb.Config == nil {
		return nil, "", errors.New("missing Incus load balancer config")
	}
	return lb, tag, nil
}

func (c *Client) OwnsReservation(ctx context.Context, res Reservation) (bool, error) {
	if res.Owner.DeploymentUID == "" || res.Owner.Namespace == "" || res.Owner.Name == "" {
		return false, errors.New("missing reservation scope")
	}
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return false, err
	}
	_, _, err := c.readReservation(server, res, probeReservation)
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
	return owned, nil
}

// ObservedReservations shares a periodic snapshot across Services to signal when recovery is needed.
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
	c.scopedObservation = nil
	if err != nil {
		return
	}
	c.scopedObservation = make(map[ServiceOwner][]netip.Addr)
	for _, lb := range objects {
		owner := reservationOwner(lb.Config)
		if owner.UID == "" {
			continue
		}
		addr := netip.MustParseAddr(lb.ListenAddress)
		if owner.DeploymentUID != "" && owner.Namespace != "" && owner.Name != "" && lb.Config[familyKey] == family(addr) {
			c.scopedObservation[owner] = append(c.scopedObservation[owner], addr)
		}
	}
}

func (c *Client) listLoadBalancers(ctx context.Context) ([]lbIdentity, error) {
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
	var objects []lbIdentity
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

func (c *Client) EnsureReservation(ctx context.Context, res Reservation, rules Rules) error {
	owner, vip := res.Owner, res.VIP
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" {
		return errors.New("missing Service ownership scope")
	}
	uid := owner.UID
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	lb, etag, err := c.readReservation(server, res, probeReservation)
	if errors.Is(err, ErrNotFound) {
		post := api.NetworkLoadBalancersPost{ListenAddress: vip.String(), NetworkLoadBalancerPut: api.NetworkLoadBalancerPut{
			Config: api.ConfigMap{uidKey: uid, familyKey: family(vip), deploymentKey: owner.DeploymentUID, namespaceKey: owner.Namespace, nameKey: owner.Name},
		}}
		// This POST creates a fully marked reservation. Neither success nor a
		// rejected create authorizes a newly appeared markerless object.
		res.AllowUnmarked = false
		err = server.CreateNetworkLoadBalancer(c.network, post)
		if err == nil {
			// A delayed reservation can survive a cancelled request. Begin forwarding only after a fresh ownership read.
			lb, etag, err = c.readReservation(server, res, requireReservation)
			if err != nil {
				return err
			}
			return c.update(server, lb, etag, rules)
		}
		createErr := requestError("create load balancer", err)
		if api.StatusErrorCheck(err, http.StatusInternalServerError) && c.forwardAt(server, vip) {
			// OVN reports an overlap with a same-network forward as HTTP 500.
			// Only a positively identified forward proves a conflict. For a
			// negative or failed lookup the original POST remains ambiguous.
			if _, targetErr := c.target(server); targetErr != nil {
				return errors.Join(createErr, targetErr)
			}
			return errors.Join(createErr, ErrConflict)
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
		lb, etag, err = c.readReservation(server, res, probeReservation)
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

func (c *Client) forwardAt(server sdk.InstanceServer, vip netip.Addr) bool {
	if !server.HasExtension("network_forward") {
		return false
	}
	forward, _, err := server.GetNetworkForward(c.network, vip.String())
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			recordRequestFailure(err)
		}
		return false
	}
	addr, err := netip.ParseAddr(forward.ListenAddress)
	return err == nil && addr == vip
}

func (c *Client) DisableReservation(ctx context.Context, res Reservation) error {
	return c.updateReservation(ctx, res, Rules{}, probeReservation)
}

func (c *Client) UpdateReservation(ctx context.Context, res Reservation, rules Rules) error {
	return c.updateReservation(ctx, res, rules, requireReservation)
}

func (c *Client) updateReservation(ctx context.Context, res Reservation, rules Rules, mode reservationReadMode) error {
	if res.Owner.DeploymentUID == "" || res.Owner.Namespace == "" || res.Owner.Name == "" {
		return errors.New("missing reservation scope")
	}
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	lb, etag, err := c.readReservation(server, res, mode)
	if err != nil {
		return err
	}
	return c.update(server, lb, etag, rules)
}

func (c *Client) update(server sdk.InstanceServer, snapshot *reservationSnapshot, etag string, rules Rules) error {
	// Missing RawMessage fails decoding. Explicit null is a valid nil slice.
	lb := api.NetworkLoadBalancerPut{Config: snapshot.Config, Description: snapshot.Description}
	if json.Unmarshal(snapshot.Ports, &lb.Ports) != nil || json.Unmarshal(snapshot.Backends, &lb.Backends) != nil {
		apiErrors.Inc()
		return errors.New("missing or invalid Incus load balancer rules")
	}
	samePorts := slices.EqualFunc(lb.Ports, rules.Ports, func(a, b api.NetworkLoadBalancerPort) bool {
		return a.Protocol == b.Protocol && a.Description == b.Description && a.ListenPort == b.ListenPort && slices.Equal(a.TargetBackend, b.TargetBackend)
	})
	if samePorts && slices.Equal(lb.Backends, rules.Backends) {
		return nil
	}
	if etag == "" {
		return errors.New("missing Incus load balancer ETag")
	}
	put := lb
	put.Ports, put.Backends = rules.Ports, rules.Backends
	if err := server.UpdateNetworkLoadBalancer(c.network, snapshot.ListenAddress, put, etag); err != nil {
		return requestError("update load balancer", err)
	}
	return nil
}

func reservationOwner(config api.ConfigMap) ServiceOwner {
	return ServiceOwner{DeploymentUID: config[deploymentKey], Namespace: config[namespaceKey], Name: config[nameKey], UID: config[uidKey]}
}

// Reservations returns deployment hints, including broken markers. Only ReadVIP authorizes writes.
func (c *Client) Reservations(ctx context.Context, deploymentUID string) ([]Reservation, error) {
	if deploymentUID == "" {
		return nil, errors.New("missing reservation scope")
	}
	objects, err := c.listLoadBalancers(ctx)
	if err != nil {
		return nil, err
	}
	var result []Reservation
	for _, lb := range objects {
		owner := reservationOwner(lb.Config)
		if owner.DeploymentUID != deploymentUID {
			continue
		}
		addr := netip.MustParseAddr(lb.ListenAddress)
		result = append(result, Reservation{Owner: owner, VIP: addr})
	}
	return result, nil
}

func (c *Client) DeleteReservation(ctx context.Context, res Reservation) error {
	if res.Owner.DeploymentUID == "" || res.Owner.Name == "" || res.Owner.Namespace == "" {
		return errors.New("missing reservation scope")
	}
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return err
	}
	before, _, err := c.readReservation(server, res, probeReservation)
	if err == nil && before.Config[claimsKey] != "" {
		return ErrConflict
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	deleteErr := server.DeleteNetworkLoadBalancer(c.network, res.VIP.String())
	if deleteErr != nil && !api.StatusErrorCheck(deleteErr, http.StatusNotFound) {
		return requestError("delete load balancer", deleteErr)
	}
	_, _, err = c.readReservation(server, res, probeReservation)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return nil
	}
	if deleteErr != nil {
		// The DELETE's 404 did not establish that the reservation was released.
		recordRequestFailure(deleteErr)
	}
	if err != nil {
		return err
	}
	return errors.New("owned load balancer still present after deletion")
}
