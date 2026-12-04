// Package config validates the controller's mounted configuration before startup.
package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	yamlv2 "go.yaml.in/yaml/v2"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

const TLSDirectory = "/var/run/incus-lb-controller/tls"

// NamespaceScope watches all namespaces when the list is omitted or empty.
type NamespaceScope []string

func (scope NamespaceScope) Contains(namespace string) bool {
	return namespace != "" && (len(scope) == 0 || slices.Contains(scope, namespace))
}

func (scope *NamespaceScope) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err != nil || names == nil {
		return errors.New("services.watchNamespaces must be a list of namespace names")
	}
	for _, name := range names {
		if len(validation.IsDNS1123Label(name)) != 0 {
			return errors.New("invalid services.watchNamespaces element")
		}
	}
	*scope = names
	return nil
}

type Config struct {
	Incus struct {
		Endpoint string `json:"endpoint"`
		Project  string `json:"project"`
		Network  string `json:"network"`
	} `json:"incus"`
	Services struct {
		WatchNamespaces NamespaceScope `json:"watchNamespaces"`
		AllowedVIPCIDRs []string       `json:"allowedVIPCIDRs"`
	} `json:"services"`
	Nodes struct {
		Selector map[string]string `json:"selector"`
	} `json:"nodes"`
}

func Load(path, tlsDirectory string) (*Config, []netip.Prefix, *tls.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := decodeConfig(data, &c); err != nil {
		return nil, nil, nil, errors.New("invalid configuration YAML or unknown field")
	}
	allowed, err := c.validate()
	if err != nil {
		return nil, nil, nil, err
	}
	transport, err := loadTLS(tlsDirectory)
	if err != nil {
		return nil, nil, nil, err
	}
	return &c, allowed, transport, nil
}

func decodeConfig(data []byte, c *Config) error {
	if err := yaml.UnmarshalStrict(data, c); err != nil {
		return err
	}
	// UnmarshalStrict reads only the first document. Reject any later config
	// that would otherwise be silently ignored.
	d := yamlv2.NewDecoder(bytes.NewReader(data))
	var sections map[string]map[string]any
	if err := d.Decode(&sections); err != nil {
		return err
	}
	// JSON matches struct fields case-insensitively. Reject ambiguous keys
	// at the two struct levels, leaving user-defined selector labels intact.
	if duplicateConfigField(sections) {
		return errors.New("duplicate configuration section")
	}
	for section, fields := range sections {
		if duplicateConfigField(fields) {
			return errors.New("duplicate configuration field")
		}
		if strings.EqualFold(section, "nodes") {
			for field, value := range fields {
				// The raw YAML map preserves key types. Losing a key during
				// JSON conversion would silently discard a selector constraint.
				if raw, ok := value.(map[any]any); ok && strings.EqualFold(field, "selector") && len(raw) != len(c.Nodes.Selector) {
					return errors.New("duplicate nodes.selector label key")
				}
			}
		}
	}
	for {
		var doc any
		err := d.Decode(&doc)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if doc != nil {
			return errors.New("multiple configuration documents")
		}
	}
}

func duplicateConfigField[V any](fields map[string]V) bool {
	for key := range fields {
		for other := range fields {
			if key != other && strings.EqualFold(key, other) {
				return true
			}
		}
	}
	return false
}

func (c *Config) validate() ([]netip.Prefix, error) {
	u, err := url.Parse(c.Incus.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("incus.endpoint must be an HTTPS server URL")
	}
	for _, field := range []struct{ name, value string }{{"incus.project", c.Incus.Project}, {"incus.network", c.Incus.Network}} {
		if strings.TrimSpace(field.value) == "" || strings.TrimSpace(field.value) != field.value || strings.ContainsAny(field.value, "/\\") {
			return nil, fmt.Errorf("invalid %s", field.name)
		}
	}
	if len(c.Nodes.Selector) == 0 {
		return nil, errors.New("nodes.selector is required")
	}
	for k, v := range c.Nodes.Selector {
		if len(validation.IsQualifiedName(k)) > 0 || len(validation.IsValidLabelValue(v)) > 0 {
			return nil, errors.New("invalid nodes.selector label")
		}
	}
	if len(c.Services.AllowedVIPCIDRs) == 0 {
		return nil, errors.New("services.allowedVIPCIDRs is required")
	}
	var allowed []netip.Prefix
	for _, cidr := range c.Services.AllowedVIPCIDRs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || p.Addr().Is4In6() {
			return nil, errors.New("invalid services.allowedVIPCIDRs prefix")
		}
		allowed = append(allowed, p.Masked())
	}
	return allowed, nil
}

func loadTLS(dir string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, errors.New("cannot load matching tls.crt and tls.key")
	}
	data, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, errors.New("cannot read ca.crt")
	}
	roots := x509.NewCertPool()
	count := 0
	for len(bytes.TrimSpace(data)) > 0 {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("invalid ca.crt PEM")
		}
		// pem.Decode skips malformed blocks until it finds a readable one.
		// Reject a damaged anchor even when a later certificate parses.
		consumed := data[:len(data)-len(rest)]
		starts := bytes.Count(consumed, []byte("\n-----BEGIN "))
		if bytes.HasPrefix(consumed, []byte("-----BEGIN ")) {
			starts++
		}
		if starts != 1 {
			return nil, errors.New("invalid ca.crt PEM")
		}
		anchor, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid certificate in ca.crt")
		}
		// Incus clusters can use a self-signed leaf. Trust the exact certificate
		// supplied by the operator; net/http still verifies the name and validity.
		if !anchor.IsCA && (!bytes.Equal(anchor.RawIssuer, anchor.RawSubject) ||
			anchor.CheckSignature(anchor.SignatureAlgorithm, anchor.RawTBSCertificate, anchor.Signature) != nil) {
			return nil, errors.New("ca.crt requires a CA or a self-signed server certificate")
		}
		roots.AddCert(anchor)
		count++
		data = rest
	}
	if count == 0 {
		return nil, errors.New("ca.crt is empty")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{cert}}, nil
}
