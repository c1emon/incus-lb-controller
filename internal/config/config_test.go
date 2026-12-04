package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	write("ca.crt", cert)
	write("tls.crt", cert)
	saveKey := func(k ed25519.PrivateKey) {
		t.Helper()
		data, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		write("tls.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data}))
	}
	saveKey(key)
	const valid = `incus: {endpoint: "https://other.example:7443", project: other, network: net2}
services: {watchNamespaces: [other-ns, backend], allowedVIPCIDRs: ["2001:db8:10::/96"]}
nodes: {selector: {edge: "west"}}
`
	path := filepath.Join(dir, "config.yaml")
	write("config.yaml", []byte(valid))
	c, p, transport, err := Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	scope := c.Services.WatchNamespaces
	if !slices.Equal(scope, []string{"other-ns", "backend"}) || !scope.Contains("backend") || scope.Contains("outside") || scope.Contains("") {
		t.Fatal("invalid configured namespace scope")
	}
	if c.Incus.Project != "other" || c.Incus.Network != "net2" || c.Nodes.Selector["edge"] != "west" || len(p) != 1 || p[0].String() != "2001:db8:10::/96" || transport.InsecureSkipVerify || transport.RootCAs == nil {
		t.Fatal("valid non-default settings lost")
	}
	const selection = "watchNamespaces: [other-ns, backend], "
	withNegativeZero := strings.Replace(valid, "project: other", "project: -0.0", 1)
	write("config.yaml", []byte("# controller configuration\n---\n"+withNegativeZero+"---\n# trailing comment\n---\n"))
	cfgWithSeparators, _, _, err := Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfgWithSeparators.Incus.Project != "-0" || !slices.Equal(cfgWithSeparators.Services.WatchNamespaces, scope) {
		t.Fatal("document delimiters changed the configured project or namespace scope")
	}
	for _, input := range []string{
		"---\n# empty first document\n---\n" + valid,
		strings.Replace(valid, selection, selection+"watchnamespaces: [], ", 1),
		strings.Replace(valid, selection, "WatchNamespaces: [], "+selection, 1),
		valid + "Services: {watchNamespaces: []}\n",
		strings.Replace(valid, "allowedVIPCIDRs:", "AllowedVIPCIDRs: ['192.0.2.17/32'], allowedVIPCIDRs:", 1),
		strings.Replace(valid, selection, "", 1) + "---\nservices: {watchNamespaces: [backend]}\n",
		strings.Replace(valid, selection, "", 1) + "---\nservices: {watchNamespace: confidential-team}\n",
		valid + "---\nservices: [confidential-team",
		strings.Replace(valid, "edge: \"west\"", "true: west, 'true': confidential-team", 1),
	} {
		write("config.yaml", []byte(input))
		if _, _, _, err := Load(path, dir); err == nil || strings.Contains(err.Error(), "confidential-team") {
			t.Fatalf("ambiguous or malformed configuration did not fail with a sanitized error: %v", err)
		}
	}
	mixedCase := strings.NewReplacer("allowedVIPCIDRs:", "AllowedVIPCIDRs:", "edge: \"west\"", "edge: west, Edge: east").Replace(valid)
	write("config.yaml", []byte(mixedCase))
	mixed, _, _, err := Load(path, dir)
	if err != nil || mixed.Nodes.Selector["edge"] != "west" || mixed.Nodes.Selector["Edge"] != "east" {
		t.Fatalf("unambiguous configuration and distinct selector keys should be accepted: %v", err)
	}
	for _, all := range []string{"", "watchNamespaces: [], "} {
		write("config.yaml", []byte(strings.Replace(valid, selection, all, 1)))
		cfg, _, _, err := Load(path, dir)
		if err != nil || !cfg.Services.WatchNamespaces.Contains("new-ns") || cfg.Services.WatchNamespaces.Contains("") {
			t.Fatalf("invalid cluster-wide scope for %q: %v", all, err)
		}
	}
	for _, bad := range []string{"watchNamespace: other-ns", "watchNamespaces: other-ns", "watchNamespaces: null", "watchNamespaces: [good, Invalid]", "watchNamespaces: [good, '']", "watchNamespaces: [good, null]", "watchNamespaces: [good, 123]"} {
		write("config.yaml", []byte(strings.Replace(valid, selection, bad+", ", 1)))
		if _, _, _, err := Load(path, dir); err == nil {
			t.Errorf("accepted invalid namespace configuration %q", bad)
		}
	}
	for _, tc := range []struct{ old, new string }{{"project: other", "project: ''"}, {"network: net2", "network: ''"}, {"other-ns", "''"}, {"https://", "http://"}, {"2001:db8:10::/96", "secret-invalid-cidr"}, {"edge: \"west\"", ""}, {"allowedVIPCIDRs", "unexpected"}} {
		write("config.yaml", []byte(strings.Replace(valid, tc.old, tc.new, 1)))
		if _, _, _, err := Load(path, dir); err == nil || strings.Contains(err.Error(), "secret-invalid-cidr") {
			t.Fatalf("expected sanitized error for %s", tc.old)
		}
	}
	write("config.yaml", []byte(valid))
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	saveKey(other)
	if _, _, _, err = Load(path, dir); err == nil {
		t.Fatal("accepted mismatched client key")
	}
	saveKey(key)
	leaf := *template
	leaf.IsCA = false
	leaf.DNSNames = []string{"io"}
	leaf.KeyUsage = x509.KeyUsageDigitalSignature
	testLeaf := func(signer ed25519.PrivateKey) *x509.Certificate {
		t.Helper()
		raw, err := x509.CreateCertificate(rand.Reader, &leaf, template, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	pinned := testLeaf(key)
	write("ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pinned.Raw}))
	cfg, err := loadTLS(dir)
	if err != nil {
		t.Fatal(err)
	}
	verify := x509.VerifyOptions{Roots: cfg.RootCAs, DNSName: "io"}
	if _, err := pinned.Verify(verify); err != nil {
		t.Fatal(err)
	}
	verify.DNSName = "other.example"
	if _, err := pinned.Verify(verify); err == nil {
		t.Fatal("accepted wrong host")
	}
	verify.DNSName = "io"
	verify.CurrentTime = leaf.NotAfter.Add(time.Minute)
	if _, err := pinned.Verify(verify); err == nil {
		t.Fatal("accepted expired leaf")
	}
	leaf.SerialNumber = big.NewInt(3)
	replacement := testLeaf(key)
	verify.CurrentTime = time.Now()
	if _, err := replacement.Verify(verify); err == nil {
		t.Fatal("accepted unpinned replacement")
	}
	bundle := append([]byte("# current and next anchors\n"), cert...)
	bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pinned.Raw})...)
	write("ca.crt", bundle)
	if _, err := loadTLS(dir); err != nil {
		t.Fatalf("rejected valid CA bundle: %v", err)
	}
	write("ca.crt", append([]byte("-----BEGIN CERTIFICATE-----\ninvalid base64\n-----END CERTIFICATE-----\n"), cert...))
	if _, _, _, err = Load(path, dir); err == nil {
		t.Fatal("accepted a CA bundle with a malformed certificate before a valid anchor")
	}
	write("ca.crt", []byte("bad"))
	if _, _, _, err = Load(path, dir); err == nil {
		t.Fatal("accepted invalid CA")
	}
}

func TestDecodeSelectorKeys(t *testing.T) {
	for _, selector := range []string{
		"true: west, 'true': east",
		"'1': west, 1.0: east",
		"1.0: west, 1: east",
	} {
		var c Config
		if err := decodeConfig([]byte("Nodes: {Selector: {"+selector+"}}"), &c); err == nil {
			t.Errorf("accepted colliding selector keys in %s", selector)
		}
	}
	var c Config
	if err := decodeConfig([]byte("nodes: {selector: {true: west, 1.0: east, Edge: north, edge: south}}"), &c); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(c.Nodes.Selector, map[string]string{"true": "west", "1": "east", "Edge": "north", "edge": "south"}) {
		t.Fatalf("distinct selector keys changed: %v", c.Nodes.Selector)
	}
}
