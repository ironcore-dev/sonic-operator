// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Endpoint is where and how the switchlet reaches kube-apiserver.
type Endpoint struct {
	// Server is the https URL of kube-apiserver.
	Server string
	// CA verifies Server.
	CA *x509.CertPool
}

// kubeClients are the API clients of one connection pool. The client
// certificate is read from the credential store on every handshake, so a
// rotated certificate is used by every new connection. A connection keeps
// the certificate of its handshake for as long as it is open, and over
// HTTP/2 one connection carries the watch, the Lease renewals and every
// other request: after a new certificate is installed, close drops every
// connection, also those in use, so that the open watch ends and every
// later request handshakes again with the new certificate.
type kubeClients struct {
	transport *http.Transport
	conns     *connSet
	// switchConfigs is a REST client for sonic.k8c.io/v1alpha1.
	switchConfigs rest.Interface
	core          kubernetes.Interface
}

var scheme = runtime.NewScheme()

func init() {
	if err := api.AddToScheme(scheme); err != nil {
		panic(err)
	}
}

// dials counts TCP connections the switchlet opened to kube-apiserver. Tests
// use it to check that a confirmation opened a new one.
var dials atomic.Int64

// Dials returns how many connections the switchlet opened to kube-apiserver.
func Dials() int64 { return dials.Load() }

// connSet holds the open connections of one transport.
type connSet struct {
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

// trackedConn is a connection of a connSet. It is added when it is dialed,
// before its TLS handshake, so that closeAll also ends a connection whose
// handshake is still running with the old certificate.
type trackedConn struct {
	net.Conn
	set  *connSet
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.set.mu.Lock()
		delete(c.set.conns, c)
		c.set.mu.Unlock()
	})
	return c.Conn.Close()
}

func (s *connSet) add(c net.Conn) net.Conn {
	tc := &trackedConn{Conn: c, set: s}
	s.mu.Lock()
	s.conns[tc] = struct{}{}
	s.mu.Unlock()
	return tc
}

// closeAll closes every open connection, idle or in use. Requests in flight
// on them fail; the transport dials new connections for later requests.
func (s *connSet) closeAll() {
	s.mu.Lock()
	open := make([]*trackedConn, 0, len(s.conns))
	for c := range s.conns {
		open = append(open, c)
	}
	s.mu.Unlock()
	for _, c := range open {
		_ = c.Close()
	}
}

// newTransport returns a transport that presents the store's current client
// certificate and verifies kube-apiserver with ep.CA. Its connections are
// added to conns.
func newTransport(ep Endpoint, creds *Credentials, conns *connSet) *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			dials.Add(1)
			return conns.add(c), nil
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    ep.CA,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				cert, _ := creds.Current()
				if cert == nil {
					return nil, errors.New("no client certificate")
				}
				return cert, nil
			},
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 0,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
	}
}

// newKubeClients builds the clients of one new connection pool.
func newKubeClients(ep Endpoint, creds *Credentials, timeout time.Duration) (*kubeClients, error) {
	conns := &connSet{conns: map[*trackedConn]struct{}{}}
	tr := newTransport(ep, creds, conns)
	httpClient := &http.Client{Transport: tr, Timeout: timeout}
	cfg := &rest.Config{Host: ep.Server, UserAgent: "sonic-switchlet", QPS: 5, Burst: 10}
	sc := rest.CopyConfig(cfg)
	sc.GroupVersion = &api.GroupVersion
	sc.APIPath = "/apis"
	sc.ContentType = runtime.ContentTypeJSON
	sc.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	rc, err := rest.RESTClientForConfigAndClient(sc, httpClient)
	if err != nil {
		return nil, fmt.Errorf("SwitchConfig client: %w", err)
	}
	core, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("core client: %w", err)
	}
	return &kubeClients{transport: tr, conns: conns, switchConfigs: rc, core: core}, nil
}

// close drops every connection of the pool, idle or in use. The clients stay
// usable: the next request dials a new connection, with the certificate the
// store holds then.
func (k *kubeClients) close() {
	if k == nil || k.transport == nil {
		return
	}
	k.transport.CloseIdleConnections()
	if k.conns != nil {
		k.conns.closeAll()
	}
}
