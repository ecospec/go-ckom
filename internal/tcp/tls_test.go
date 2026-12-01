package tcp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"
)

func testCertificate(t *testing.T, serial int64, usage x509.ExtKeyUsage, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (tls.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	mustOK(t, err)
	now := time.Now()
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "ckom.test"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true,
	}
	if parent == nil {
		cert.IsCA, cert.KeyUsage = true, x509.KeyUsageCertSign
		parent, parentKey = cert, key
	} else {
		cert.DNSNames = []string{"ckom.test", "localhost"}
		cert.ExtKeyUsage = []x509.ExtKeyUsage{usage}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, &key.PublicKey, parentKey)
	mustOK(t, err)
	leaf, err := x509.ParseCertificate(der)
	mustOK(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, key
}

func TestTLSAndSNI(t *testing.T) {
	ca, key := testCertificate(t, 1, 0, nil, nil)
	serverCert, _ := testCertificate(t, 2, x509.ExtKeyUsageServerAuth, ca.Leaf, key)
	clientCert, _ := testCertificate(t, 3, x509.ExtKeyUsageClientAuth, ca.Leaf, key)
	roots := x509.NewCertPool()
	roots.AddCert(ca.Leaf)
	for _, name := range []string{"", "ckom.test"} {
		label := name
		if label == "" {
			label = "endpoint SNI"
		}
		t.Run(label, func(t *testing.T) {
			wantSNI := name
			server := &tls.Config{Certificates: []tls.Certificate{serverCert}}
			client := &tls.Config{RootCAs: roots, ServerName: name}
			if name == "" {
				wantSNI = "localhost"
			} else {
				server.ClientCAs, server.ClientAuth = roots, tls.RequireAndVerifyClientCert
				client.Certificates = []tls.Certificate{clientCert}
			}
			addr := mockServer(t, func(raw net.Conn) {
				secured := tls.Server(raw, server)
				mustOK(t, secured.HandshakeContext(t.Context()))
				state := secured.ConnectionState()
				equal(t, state.ServerName, wantSNI)
				if name != "" {
					equal(t, len(state.VerifiedChains), 1)
					equal(t, state.PeerCertificates[0].SerialNumber.Int64(), 3)
				}
				p := newPeer(secured)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				p.ping(t)
			})
			_, port, err := net.SplitHostPort(addr)
			mustOK(t, err)
			addr = net.JoinHostPort("localhost", port)
			c := mockClient(t, Config{Addrs: []string{addr}, TLSConfig: client})
			mustOK(t, c.Ping(t.Context()))
			equal(t, client.ServerName, name)
		})
	}
}
