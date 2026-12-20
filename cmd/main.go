package main

import (
	"context"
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

func main() {
	flag.StringVar(&port, "port", ":8080", "HTTP server port")
	flag.StringVar(&peers, "peers", "", "Comma-separated list of peer addresses")
	flag.StringVar(&configFile, "config", "", "Configuration file path")
	flag.StringVar(&nodeID, "node-id", "", "Unique node identifier")
	walDir := flag.String("wal-dir", "", "Enable a per-node write-ahead log in this directory")
	respAddr := flag.String("resp", "", "Optional Redis-compatible bind address, e.g. 127.0.0.1:6379")
	respConsistency := flag.String("resp-consistency", "ONE", "RESP write threshold (ONE, QUORUM, ALL)")
	repairInterval := flag.Duration("repair-interval", 5*time.Second, "Peer version repair interval (0 disables)")
	flag.Parse()

	// Load configuration
	config, err := src.LoadConfig(configFile)
	if err != nil {
		log.Fatalf("Cannot load configuration: %v", err)
	}

	// Override config with command line flags
	if port != ":8080" {
		config.Server.Port = port
	}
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
	level, err := src.ParseConsistencyLevel(*respConsistency)
	if err != nil {
		log.Fatal(err)
	}
	if *respAddr != "" && config.Security.RequireAuth {
		log.Fatal("RESP does not support authentication")
	}
	// Bind sockets before opening storage, so an accidental duplicate launch
	// on the same ports never touches an active log.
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
	cs, err := src.OpenCacheServer(peerList, config.Cluster.NodeID, config.Persistence, *repairInterval)
	if err != nil {
		log.Fatal(err)
	}
	defer cs.Close()

	// Setup HTTP routes
	http.HandleFunc("/set", cs.SecureSetHandler)
	http.HandleFunc("/get", cs.SecureGetHandler)
	http.HandleFunc("/delete", cs.DeleteHandler)
	http.HandleFunc("/internal/repair", cs.RepairHandler)
	http.HandleFunc("/health", cs.HealthHandler)
	http.HandleFunc("/stats", cs.StatsHandler)
	http.HandleFunc("/metrics", cs.MetricsHandler)
	http.HandleFunc("/metrics/json", cs.DetailedMetricsHandler)
	http.HandleFunc("/cluster/status", cs.ClusterStatusHandler)
	http.HandleFunc("/cluster/vote", cs.ClusterVoteHandler)
	http.HandleFunc("/cluster/heartbeat", cs.ClusterHeartbeatHandler)

	server := &http.Server{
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
	log.Printf("Listening on %s with %d configured peers", listener.Addr(), len(peerList)-1)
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
