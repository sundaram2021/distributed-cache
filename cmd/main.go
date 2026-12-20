package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	src "github.com/sundaram2021/distributed-cache/src"
)

var port string
var peers string
var configFile string
var nodeID string

func readToken(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		log.Fatal("token file must contain one nonempty line")
	}
	return token
}

func main() {
	flag.StringVar(&port, "port", "127.0.0.1:8080", "HTTP server port")
	flag.StringVar(&peers, "peers", "", "Comma-separated list of peer addresses")
	flag.StringVar(&configFile, "config", "", "Configuration file path")
	flag.StringVar(&nodeID, "node-id", "", "Unique node identifier")
	walDir := flag.String("wal-dir", "", "Enable a per-node write-ahead log in this directory")
	walKeyFile := flag.String("wal-key-file", "", "Read the encryption key for the legacy WAL from this file")
	respAddr := flag.String("resp", "", "Optional Redis-compatible bind address, e.g. 127.0.0.1:6379")
	respConsistency := flag.String("resp-consistency", "ONE", "RESP read and write threshold (ONE, QUORUM, ALL)")
	repairInterval := flag.Duration("repair-interval", 5*time.Second, "Peer version repair interval (0 disables)")
	authFile := flag.String("auth-token-file", "", "Read a bearer token for HTTP and RESP from this file")
	peerFile := flag.String("peer-token-file", "", "Read a distinct shared cluster token from this file")
	certFile := flag.String("tls-cert", "", "Server certificate chain for HTTP and RESP")
	keyFile := flag.String("tls-key", "", "Server private key for HTTP and RESP")
	caFile := flag.String("tls-ca", "", "PEM roots for verifying HTTPS peer certificates")
	compactBytes := flag.Int64("wal-compact-bytes", -1, "WAL compaction growth in bytes (default 10 MiB, 0 disables)")
	raftMembers := flag.String("raft-members", "", "Allowed Raft origins as comma-separated id=http[s]://host:port including this node")
	raftDir := flag.String("raft-dir", "", "Private Raft state directory for this node")
	raftBootstrap := flag.String("raft-bootstrap", "", "Original comma-separated voter IDs, default all allowed origins")
	raftAdmin := flag.String("raft-admin-token-file", "", "Enable Raft membership administration with a dedicated bearer token")
	flag.Parse()

	// Load configuration
	config, err := src.LoadConfig(configFile)
	if err != nil {
		log.Fatalf("Cannot load configuration: %v", err)
	}

	// Override config with command line flags
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			config.Server.Port = port
		}
	})
	if nodeID != "" {
		config.Cluster.NodeID = nodeID
	}

	// Parse peers
	var peerList []string
	if peers != "" {
		peerList = strings.Split(peers, ",")
	} else {
		peerList = config.Cluster.Peers
	}

	// Add self to peer list
	peerList = append(peerList, "self")

	// Create cache server
	if config.Cluster.NodeID == "" {
		config.Cluster.NodeID = "http://" + config.Server.Port
	}
	if *walDir != "" {
		config.Persistence.Enabled = true
		config.Persistence.WALDir = *walDir
	}
	if *walKeyFile != "" {
		config.Persistence.EncryptionKeyFile = *walKeyFile
	}
	if config.Persistence.EncryptionKeyFile != "" && !config.Persistence.Enabled {
		log.Fatal("WAL encryption requires enabled persistence or -wal-dir")
	}
	level, err := src.ParseConsistencyLevel(*respConsistency)
	if err != nil {
		log.Fatal(err)
	}
	if *authFile != "" {
		config.Security.AuthTokens = []string{readToken(*authFile)}
		config.Security.RequireAuth = true
	}
	if *peerFile != "" {
		config.Security.PeerToken = readToken(*peerFile)
	}
	if *certFile != "" {
		config.Security.TLSCertFile = *certFile
	}
	if *keyFile != "" {
		config.Security.TLSKeyFile = *keyFile
	}
	if *caFile != "" {
		config.Security.TLSCAFile = *caFile
	}
	if *compactBytes < -1 {
		log.Fatal("wal-compact-bytes must be nonnegative")
	}
	if *compactBytes >= 0 {
		config.Persistence.CompactionSize = *compactBytes
	}
	var serverTLS *tls.Config
	if config.Security.TLSCertFile != "" || config.Security.TLSKeyFile != "" {
		cert, err := tls.LoadX509KeyPair(config.Security.TLSCertFile, config.Security.TLSKeyFile)
		if err != nil {
			log.Fatal(err)
		}
		serverTLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}
	// Bind sockets before opening storage, so an accidental duplicate launch
	// on the same ports never touches an active log.
	if err := src.ValidateListeners(config.Security, config.Server.Port, *respAddr); err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", config.Server.Port)
	if err != nil {
		log.Fatal(err)
	}
	var resp net.Listener
	if *respAddr != "" {
		resp, err = net.Listen("tcp", *respAddr)
		if err != nil {
			log.Fatal(err)
		}
	}
	if serverTLS != nil {
		listener = tls.NewListener(listener, serverTLS)
		if resp != nil {
			resp = tls.NewListener(resp, serverTLS)
		}
	}
	var cs *src.CacheServer
	if *raftMembers != "" || *raftDir != "" || *raftBootstrap != "" || *raftAdmin != "" {
		if config.Persistence.Enabled || len(peerList) != 1 || level == src.ALL || *raftMembers == "" {
			log.Fatal("Raft requires -raft-members and -raft-dir and cannot be mixed with WAL, legacy peers or ALL")
		}
		level = src.QUORUM
		*respConsistency = "RAFT"
		options := src.RaftOptions{Bootstrap: *raftBootstrap}
		if *raftAdmin != "" {
			options.AdminToken = readToken(*raftAdmin)
		}
		cs, err = src.OpenRaftServerWithOptions(*raftMembers, config.Cluster.NodeID, *raftDir, config.Security, options)
		if err == nil {
			if err = cs.ApplyRuntimeConfig(config); err != nil {
				cs.Close()
			}
		}
	} else {
		cs, err = src.OpenConfiguredCacheServer(peerList, config, *repairInterval)
	}
	if err != nil {
		log.Fatal(err)
	}
	defer cs.Close()

	server := &http.Server{
		Handler: cs.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second,
		Addr: config.Server.Port, ReadTimeout: config.Server.ReadTimeout,
		WriteTimeout: config.Server.WriteTimeout, MaxHeaderBytes: config.Server.MaxHeaderBytes,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveDone := make(chan error, 2)
	var respDone chan struct{}
	if resp != nil {
		respDone = make(chan struct{})
		log.Printf("Listening for RESP on %s (%s)", resp.Addr(), *respConsistency)
		go func() { defer close(respDone); serveDone <- cs.ServeRESP(ctx, resp, level) }()
	}
	go func() { serveDone <- server.Serve(listener) }()
	if *raftMembers != "" {
		log.Printf("Raft node %s listening on %s", config.Cluster.NodeID, listener.Addr())
	} else {
		log.Printf("Listening on %s with %d configured peers", listener.Addr(), len(peerList)-1)
	}
	select {
	case err := <-serveDone:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("Cache server stopped: %v", err)
		}
	case <-ctx.Done():
	}
	stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("Graceful shutdown failed: %v", err)
	}
	if respDone != nil {
		<-respDone
	}
	log.Println("Server stopped")
}
