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
	cs := src.NewCacheServerWithID(peerList, config.Cluster.NodeID)

	// Setup HTTP routes
	http.HandleFunc("/set", cs.SecureSetHandler)
	http.HandleFunc("/get", cs.SecureGetHandler)
	http.HandleFunc("/health", cs.HealthHandler)
	http.HandleFunc("/stats", cs.StatsHandler)
	http.HandleFunc("/metrics", cs.MetricsHandler)
	http.HandleFunc("/metrics/json", cs.DetailedMetricsHandler)
	http.HandleFunc("/cluster/status", cs.ClusterStatusHandler)
	http.HandleFunc("/cluster/vote", cs.ClusterVoteHandler)
	http.HandleFunc("/cluster/heartbeat", cs.ClusterHeartbeatHandler)

	// Bind first so a busy port causes a nonzero exit rather than a false start.
	listener, err := net.Listen("tcp", config.Server.Port)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Addr: config.Server.Port, ReadTimeout: config.Server.ReadTimeout,
		WriteTimeout: config.Server.WriteTimeout, MaxHeaderBytes: config.Server.MaxHeaderBytes,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	log.Printf("Listening on %s with %d configured peers", listener.Addr(), len(peerList)-1)
	select {
	case err := <-serveDone:
		if err != http.ErrServerClosed {
			log.Fatalf("Cache server stopped: %v", err)
		}
		return
	case <-ctx.Done():
		stop()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("Graceful shutdown failed: %v", err)
	}
	log.Println("Server stopped")
}
