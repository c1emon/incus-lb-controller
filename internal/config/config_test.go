package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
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
services: {watchNamespace: other-ns, allowedVIPCIDRs: ["2001:db8:10::/96"]}
nodes: {selector: {edge: "west"}}
`
	path := filepath.Join(dir, "config.yaml")
	write("config.yaml", []byte(valid))
	c, p, transport, err := Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Incus.Project != "other" || c.Incus.Network != "net2" || c.Services.WatchNamespace != "other-ns" || c.Nodes.Selector["edge"] != "west" || len(p) != 1 || p[0].String() != "2001:db8:10::/96" || transport.InsecureSkipVerify || transport.RootCAs == nil {
		t.Fatal("valid non-default settings lost")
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
	write("ca.crt", []byte("bad"))
	if _, _, _, err = Load(path, dir); err == nil {
		t.Fatal("accepted invalid CA")
	}
}
