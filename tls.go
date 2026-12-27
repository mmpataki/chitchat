package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Browsers only allow microphone and notifications on HTTPS, so the server
// makes its own CA. The CA is name-constrained to private addresses: a device
// that trusts it cannot be fooled about any public site, even if the key leaks.

var privateNets = func() (out []*net.IPNet) {
	for _, s := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
		"169.254.0.0/16", "127.0.0.0/8", "::1/128", "fc00::/7", "fe80::/10"} {
		_, n, _ := net.ParseCIDR(s)
		out = append(out, n)
	}
	return
}()

func localIPs() (ips []net.IP) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || strings.HasPrefix(i.Name, "docker") ||
			strings.HasPrefix(i.Name, "br-") || strings.HasPrefix(i.Name, "veth") {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			if slices.ContainsFunc(privateNets, func(p *net.IPNet) bool { return p.Contains(n.IP) }) {
				ips = append(ips, n.IP)
			}
		}
	}
	return
}

func readPair(base string) (*x509.Certificate, tls.Certificate, error) {
	c, err := tls.LoadX509KeyPair(base+".crt", base+".key")
	if err != nil {
		return nil, c, err
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	return leaf, c, err
}

func writePair(base string, tmpl, parent *x509.Certificate, signer any) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	if signer == nil {
		parent, signer = tmpl, key
	}
	tmpl.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return err
	}
	tmpl.NotBefore = time.Now().Add(-24 * time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(base+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(base+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
}

func localCert(dir string) (tls.Certificate, error) {
	dir = filepath.Join(dir, "tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	host, _ := os.Hostname()
	host = strings.ToLower(host)
	caBase, srvBase := filepath.Join(dir, "ca"), filepath.Join(dir, "server")

	ca, caPair, err := readPair(caBase)
	if os.IsNotExist(err) {
		dns := []string{"localhost", "local"}
		if host != "" {
			dns = append(dns, host)
		}
		err = writePair(caBase, &x509.Certificate{
			Subject:                     pkix.Name{CommonName: "Local Chat CA (" + host + ")"},
			NotAfter:                    time.Now().AddDate(10, 0, 0),
			IsCA:                        true,
			BasicConstraintsValid:       true,
			MaxPathLenZero:              true,
			KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         dns,
			PermittedIPRanges:           privateNets,
		}, nil, nil)
		if err == nil {
			ca, caPair, err = readPair(caBase)
		}
	}
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("local CA: %w", err)
	}

	ips := localIPs()
	leaf, pair, err := readPair(srvBase)
	fresh := err == nil && time.Until(leaf.NotAfter) > 30*24*time.Hour && leaf.CheckSignatureFrom(ca) == nil
	for _, ip := range ips {
		fresh = fresh && leaf.VerifyHostname(ip.String()) == nil
	}
	if fresh {
		return pair, nil
	}
	if leaf != nil && leaf.CheckSignatureFrom(ca) == nil {
		// Keep recent addresses, so moving between two networks settles on one certificate.
		for _, ip := range leaf.IPAddresses {
			if len(ips) < 20 && ip.To4() != nil && !slices.ContainsFunc(ips, ip.Equal) {
				ips = append(ips, ip)
			}
		}
	}
	names := []string{"localhost"}
	if slices.Contains(ca.PermittedDNSDomains, host) && host != "localhost" {
		names = append(names, host)
	}
	if host != "" && !strings.Contains(host, ".") {
		names = append(names, host+".local")
	}
	err = writePair(srvBase, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "Local Chat"},
		NotAfter:    time.Now().AddDate(0, 0, 800), // Apple rejects more than 825 days
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    names,
		IPAddresses: append(ips, net.IPv6loopback),
	}, ca, caPair.PrivateKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	_, pair, err = readPair(srvBase)
	return pair, err
}

// liveCert keeps the certificate valid for the addresses this machine has now:
// at boot the network may not be up yet, and laptops move between networks.
type liveCert struct {
	dir  string
	pair atomic.Pointer[tls.Certificate]
}

func (l *liveCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) { return l.pair.Load(), nil }

func (l *liveCert) refresh() error {
	pair, err := localCert(l.dir)
	if err == nil {
		l.pair.Store(&pair)
	}
	return err
}

func (l *liveCert) watch(every time.Duration) {
	last, checked := fmt.Sprint(localIPs()), time.Now()
	for range time.Tick(every) {
		now := fmt.Sprint(localIPs())
		if now == last && time.Since(checked) < 24*time.Hour { // daily, for renewal
			continue
		}
		if err := l.refresh(); err != nil {
			log.Print("updating certificate: ", err)
			continue
		}
		if now != last {
			log.Print("addresses are now ", now)
		}
		last, checked = now, time.Now()
	}
}

// muxListener serves TLS and redirects plain http:// on the same port, so
// typing "host:8443" into a browser works.
type muxListener struct {
	net.Listener
	cfg  *tls.Config
	out  chan net.Conn
	errs chan error
}

type peeked struct {
	net.Conn
	r *bufio.Reader
}

func (p peeked) Read(b []byte) (int, error) { return p.r.Read(b) }

func newMux(l net.Listener, cfg *tls.Config) *muxListener {
	m := &muxListener{l, cfg, make(chan net.Conn), make(chan error, 1)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Temporary() { // e.g. out of file descriptors
					time.Sleep(100 * time.Millisecond)
					continue
				}
				m.errs <- err
				return
			}
			go m.sniff(c)
		}
	}()
	return m
}

func (m *muxListener) sniff(c net.Conn) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReaderSize(c, 1024)
	b, err := r.Peek(1)
	if err != nil {
		c.Close()
		return
	}
	if b[0] == 0x16 { // TLS handshake record
		c.SetDeadline(time.Time{})
		m.out <- tls.Server(peeked{c, r}, m.cfg)
		return
	}
	defer c.Close()
	line, err := r.ReadSlice('\n')
	if err != nil {
		return
	}
	path := "/"
	if f := strings.Fields(string(line)); len(f) == 3 && strings.HasPrefix(f[1], "/") {
		path = f[1]
	}
	host := ""
	for range 50 {
		line, err = r.ReadSlice('\n')
		if err != nil || len(line) <= 2 {
			break
		}
		if k, v, ok := strings.Cut(string(line), ":"); ok && strings.EqualFold(k, "host") {
			host = strings.TrimSpace(v)
		}
	}
	if host != "" {
		fmt.Fprintf(c, "HTTP/1.1 307 %s\r\nLocation: https://%s%s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
			http.StatusText(307), host, path)
	}
}

func (m *muxListener) Accept() (net.Conn, error) {
	select {
	case c := <-m.out:
		return c, nil
	case err := <-m.errs:
		return nil, err
	}
}
