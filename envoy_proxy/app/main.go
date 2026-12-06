package main

import (
	"bytes"
	"crypto/sha256"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	bootstrap "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	router "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	patch "github.com/geraldo-labs/merge-struct"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
)

var opt = options{
	Domain:        "*",
	FullChain:     "fullchain.pem",
	PrivKey:       "privkey.pem",
	HAPort:        8123,
	ExposeMetrics: false,
	OutputFile:    "/data/envoy.json",
	SSLDir:        "/ssl",
	SDSDir:        "/data/sds",
}

const (
	// name of the SDS secret holding the server certificate
	certSecretName = "server_cert"
	// file (inside SDSDir) that Envoy reads the certificate secret from
	certSecretFile = "server_cert.json"
	// how often to check the certificate files for changes
	certPollInterval = 30 * time.Second
)

type options struct {
	Domain        string `json:"domain"`
	FullChain     string `json:"ssl_fullchain"`
	PrivKey       string `json:"ssl_privkey"`
	HAPort        int    `json:"ha_port"`
	ExposeMetrics bool   `json:"expose_metrics"`
	RedirectHTTP  bool   `json:"redirect_http"`
	OutputFile    string `json:"output_file"`
	SSLDir        string `json:"ssl_dir"`
	SDSDir        string `json:"sds_dir"`
}

func init() {
	defer func() {
		out, err := json.Marshal(opt)
		if err != nil {
			panic(err)
		}
		log.Printf("using config options: %s", out)
	}()

	configPath := "/data/options.json"

	// allow override for testing
	if os.Getenv("CONFIG_PATH") != "" {
		configPath = os.Getenv("CONFIG_PATH")
	}

	configFile, err := os.Open(configPath)
	if err != nil {
		log.Printf("could not open config file, continue with defaults: %v", err)
		return
	}
	defer configFile.Close()

	var fileOpts options
	if err := json.NewDecoder(configFile).Decode(&fileOpts); err != nil {
		log.Printf("could not parse config file, continue with defaults: %v", err)
		return
	}

	patch.Struct(&opt, fileOpts)
}

// httpListener sets up a listener for unencrypted HTTP traffic
// with a route that redirects everything to HTTPS
func httpListener() *listener.Listener {
	return &listener.Listener{
		Name:    "listener_http",
		Address: coreAddress("0.0.0.0", 80),
		FilterChains: []*listener.FilterChain{
			{
				Filters: []*listener.Filter{
					{
						Name: "envoy.filters.network.http_connection_manager",
						ConfigType: &listener.Filter_TypedConfig{
							TypedConfig: messageToAny(&hcm.HttpConnectionManager{
								StatPrefix: "http_redirect",
								CodecType:  hcm.HttpConnectionManager_AUTO,
								RouteSpecifier: &hcm.HttpConnectionManager_RouteConfig{
									RouteConfig: &route.RouteConfiguration{
										Name: "local_route_http",
										VirtualHosts: []*route.VirtualHost{
											{
												Name:    "local_service_http",
												Domains: []string{opt.Domain},
												Routes: []*route.Route{
													{
														Match: prefixMatch("/"),
														Action: &route.Route_Redirect{
															Redirect: &route.RedirectAction{
																SchemeRewriteSpecifier: &route.RedirectAction_HttpsRedirect{
																	HttpsRedirect: true,
																},
																PortRedirect: 443, // assume user wants port 80 redirected to 443
															},
														},
													},
												},
											},
										},
									},
								},
								HttpFilters: []*hcm.HttpFilter{
									routerFilter(),
								},
							}),
						},
					},
				},
			},
		},
	}
}

func routerFilter() *hcm.HttpFilter {
	return &hcm.HttpFilter{
		Name: wellknown.Router,
		ConfigType: &hcm.HttpFilter_TypedConfig{
			TypedConfig: messageToAny(&router.Router{}),
		},
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "watch-certs" {
		watchCerts(certPollInterval)
		return
	}
	generateConfig()
}

// generateConfig writes the Envoy bootstrap config and the initial
// certificate secret that it references.
func generateConfig() {
	cert, key, notAfter, err := loadKeyPair()
	if err != nil {
		log.Fatalf("Failed to load certificate: %v", err)
	}
	if err := writeCertSecret(cert, key); err != nil {
		log.Fatalf("Failed to write certificate secret: %v", err)
	}
	log.Printf("wrote certificate secret (expires %s)", notAfter.Format(time.RFC3339))

	routes := []*route.Route{
		{
			Match:  prefixMatch("/"),
			Action: routeToCluster("service_homeassistant", time.Minute*3),
		},
	}

	if opt.ExposeMetrics {
		routes = append([]*route.Route{metricsRoute()}, routes...)
	}

	managerConfig := messageToAny(httpManager(routes))

	// Listeners
	listeners := []*listener.Listener{
		{
			Name:    "listener_0",
			Address: coreAddress("0.0.0.0", 443),
			FilterChains: []*listener.FilterChain{
				{
					Filters: []*listener.Filter{
						{
							Name: wellknown.HTTPConnectionManager,
							ConfigType: &listener.Filter_TypedConfig{
								TypedConfig: managerConfig,
							},
						},
					},
					TransportSocket: &core.TransportSocket{
						Name: wellknown.TransportSocketTls,
						ConfigType: &core.TransportSocket_TypedConfig{
							TypedConfig: messageToAny(tlsContext()),
						},
					},
				},
			},
		},
	}

	if opt.RedirectHTTP {
		listeners = append(listeners, httpListener())
	}

	admin := &bootstrap.Admin{
		Address: udsAddress("/tmp/admin.sock"),
	}

	// Clusters
	clusters := []*cluster.Cluster{
		{
			Name: "service_homeassistant",
			ClusterDiscoveryType: &cluster.Cluster_Type{
				Type: cluster.Cluster_LOGICAL_DNS,
			},
			ConnectTimeout: durationpb.New(250 * time.Millisecond),
			LoadAssignment: &endpoint.ClusterLoadAssignment{
				ClusterName: "service_homeassistant",
				Endpoints: []*endpoint.LocalityLbEndpoints{
					{
						LbEndpoints: []*endpoint.LbEndpoint{
							{
								HostIdentifier: &endpoint.LbEndpoint_Endpoint{
									Endpoint: &endpoint.Endpoint{
										Address: coreAddress("homeassistant.local.hass.io", opt.HAPort),
									},
								},
							},
						},
					},
				},
			},
			LbPolicy:        cluster.Cluster_ROUND_ROBIN,
			DnsLookupFamily: cluster.Cluster_V4_ONLY,
		},
		{
			Name: "admin_interface",
			ClusterDiscoveryType: &cluster.Cluster_Type{
				Type: cluster.Cluster_STATIC,
			},
			ConnectTimeout: durationpb.New(250 * time.Millisecond),
			LoadAssignment: &endpoint.ClusterLoadAssignment{
				ClusterName: "admin_interface",
				Endpoints: []*endpoint.LocalityLbEndpoints{
					{
						LbEndpoints: []*endpoint.LbEndpoint{
							{
								HostIdentifier: &endpoint.LbEndpoint_Endpoint{
									Endpoint: &endpoint.Endpoint{
										Address: udsAddress("/tmp/admin.sock"),
									},
								},
							},
						},
					},
				},
			},
			LbPolicy: cluster.Cluster_ROUND_ROBIN,
		},
	}

	// Construct the overall config
	config := &bootstrap.Bootstrap{
		// SDS requires a node id and cluster, even for file-based sources
		Node: &core.Node{
			Id:      "envoy_proxy",
			Cluster: "homeassistant",
		},
		StaticResources: &bootstrap.Bootstrap_StaticResources{
			Listeners: listeners,
			Clusters:  clusters,
		},
		Admin: admin,
	}

	b, err := protojson.Marshal(config)
	if err != nil {
		log.Fatalf("Failed to marshal config to JSON: %v", err)
	}

	err = os.WriteFile(opt.OutputFile, b, os.ModePerm)
	if err != nil {
		log.Fatalf("Failed to write config to file: %v", err)
	}
}

func coreAddress(host string, port int) *core.Address {
	return &core.Address{
		Address: &core.Address_SocketAddress{
			SocketAddress: &core.SocketAddress{
				Address: host,
				PortSpecifier: &core.SocketAddress_PortValue{
					PortValue: uint32(port),
				},
			},
		},
	}
}

func udsAddress(path string) *core.Address {
	return &core.Address{
		Address: &core.Address_Pipe{
			Pipe: &core.Pipe{
				Path: path,
			},
		},
	}
}

func metricsRoute() *route.Route {
	routeAction := routeToCluster("admin_interface", time.Second*20)
	routeAction.Route.PrefixRewrite = "/stats/prometheus"
	return &route.Route{
		Match:  pathMatch("/internal/metrics"),
		Action: routeAction,
	}
}

func messageToAny(msg proto.Message) *anypb.Any {
	a, _ := anypb.New(msg)
	return a
}

func httpManager(routes []*route.Route) *hcm.HttpConnectionManager {
	return &hcm.HttpConnectionManager{
		StatPrefix: "ingress_http",
		UpgradeConfigs: []*hcm.HttpConnectionManager_UpgradeConfig{
			{
				UpgradeType: "websocket",
			},
		},
		RouteSpecifier: &hcm.HttpConnectionManager_RouteConfig{
			RouteConfig: &route.RouteConfiguration{
				Name: "local_route",
				VirtualHosts: []*route.VirtualHost{
					{
						Name:    "local_service",
						Domains: []string{opt.Domain},
						Routes:  routes,
					},
				},
			},
		},
		HttpFilters: []*hcm.HttpFilter{
			routerFilter(),
		},
	}
}

func prefixMatch(prefix string) *route.RouteMatch {
	return &route.RouteMatch{
		PathSpecifier: &route.RouteMatch_Prefix{
			Prefix: prefix,
		},
	}
}

func pathMatch(path string) *route.RouteMatch {
	return &route.RouteMatch{
		PathSpecifier: &route.RouteMatch_Path{
			Path: path,
		},
	}
}

func routeToCluster(clusterName string, routeTimeout time.Duration) *route.Route_Route {
	return &route.Route_Route{
		Route: &route.RouteAction{
			ClusterSpecifier: &route.RouteAction_Cluster{
				Cluster: clusterName,
			},
			Timeout: durationpb.New(routeTimeout),
		},
	}
}

func inlineBytes(b []byte) *core.DataSource {
	return &core.DataSource{
		Specifier: &core.DataSource_InlineBytes{
			InlineBytes: b,
		},
	}
}

// tlsContext serves the certificate via file-based SDS rather than static
// file paths, so Envoy picks up renewed certificates without a restart.
// Envoy reloads the secret whenever certSecretFile is moved into SDSDir.
func tlsContext() *tls.DownstreamTlsContext {
	return &tls.DownstreamTlsContext{
		CommonTlsContext: &tls.CommonTlsContext{
			// require TLS 1.3; key exchange keeps Envoy's defaults, which
			// prefer the hybrid post-quantum X25519MLKEM768 group
			TlsParams: &tls.TlsParameters{
				TlsMinimumProtocolVersion: tls.TlsParameters_TLSv1_3,
			},
			TlsCertificateSdsSecretConfigs: []*tls.SdsSecretConfig{
				{
					Name: certSecretName,
					SdsConfig: &core.ConfigSource{
						ResourceApiVersion: core.ApiVersion_V3,
						ConfigSourceSpecifier: &core.ConfigSource_PathConfigSource{
							PathConfigSource: &core.PathConfigSource{
								Path: filepath.Join(opt.SDSDir, certSecretFile),
								WatchedDirectory: &core.WatchedDirectory{
									Path: opt.SDSDir,
								},
							},
						},
					},
				},
			},
		},
	}
}

// loadKeyPair reads the certificate chain and private key and checks that
// they form a valid pair. This also catches a half-finished renewal, where
// the new certificate has been written but the matching key has not.
func loadKeyPair() (cert, key []byte, notAfter time.Time, err error) {
	cert, err = os.ReadFile(filepath.Join(opt.SSLDir, opt.FullChain))
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	key, err = os.ReadFile(filepath.Join(opt.SSLDir, opt.PrivKey))
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	pair, err := cryptotls.X509KeyPair(cert, key)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("invalid certificate/key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("parse certificate: %w", err)
	}
	return cert, key, leaf.NotAfter, nil
}

// writeCertSecret writes the certificate and key inline into an SDS
// DiscoveryResponse file, replacing the old file with an atomic rename so
// Envoy never reads a partial file and its directory watch fires.
func writeCertSecret(cert, key []byte) error {
	secret := &tls.Secret{
		Name: certSecretName,
		Type: &tls.Secret_TlsCertificate{
			TlsCertificate: &tls.TlsCertificate{
				CertificateChain: inlineBytes(cert),
				PrivateKey:       inlineBytes(key),
			},
		},
	}
	secretJSON, err := protojson.Marshal(messageToAny(secret))
	if err != nil {
		return err
	}
	// the file holds a DiscoveryResponse; build the one-field wrapper by
	// hand to avoid pulling the gRPC-dependent discovery package
	b, err := json.Marshal(map[string][]json.RawMessage{
		"resources": {secretJSON},
	})
	if err != nil {
		return err
	}

	if err := os.MkdirAll(opt.SDSDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(opt.SDSDir, ".tmp-"+certSecretFile+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(opt.SDSDir, certSecretFile))
}

// watchCerts polls the certificate files and republishes the SDS secret
// when they change. It polls rather than using inotify because the
// certificate files may be rewritten in place by another add-on.
func watchCerts(interval time.Duration) {
	log.Printf("watching %s and %s for changes every %s",
		filepath.Join(opt.SSLDir, opt.FullChain), filepath.Join(opt.SSLDir, opt.PrivKey), interval)

	var published [sha256.Size]byte
	var lastErr string
	for ; ; time.Sleep(interval) {
		cert, key, notAfter, err := loadKeyPair()
		if err != nil {
			// only log when the error changes, to avoid flooding the log
			if err.Error() != lastErr {
				log.Printf("certificate not updated, keeping current one: %v", err)
				lastErr = err.Error()
			}
			continue
		}
		lastErr = ""

		sum := sha256.Sum256(bytes.Join([][]byte{cert, key}, []byte{0}))
		if sum == published {
			continue
		}
		if err := writeCertSecret(cert, key); err != nil {
			log.Printf("failed to write certificate secret: %v", err)
			continue
		}
		published = sum
		log.Printf("published certificate (expires %s)", notAfter.Format(time.RFC3339))
	}
}
