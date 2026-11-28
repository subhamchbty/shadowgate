package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"
)

type config struct {
	port      int
	version   string
	latency   time.Duration
	errorRate float64
}

type application struct {
	config config
}

type User struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type UpstreamResponse struct {
	Version   string  `json:"version"`
	Latency   int     `json:"latency_ms"`
	ErrorRate float64 `json:"error_rate"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	User      User    `json:"user"`
}

type HealthResponse struct {
	Status string `json:"status"`
}

func main() {
	var cfg config

	flag.IntVar(&cfg.port, "port", 9001, "Port to run the server on")
	flag.StringVar(&cfg.version, "version", "v1", "Upstream version")
	flag.DurationVar(&cfg.latency, "latency", 0, "Artificial latency duration (e.g., 100ms, 1s)")
	flag.Float64Var(&cfg.errorRate, "error-rate", 0.0, "Artificial error rate (0.0 to 1.0)")

	flag.Parse()

	if cfg.errorRate < 0.0 || cfg.errorRate > 1.0 {
		log.Fatalf("Invalid error rate: %f. Must be between 0.0 and 1.0", cfg.errorRate)
	}

	app := &application{config: cfg}

	mux := http.NewServeMux()

	mux.HandleFunc("/", app.homeHandler)
	mux.HandleFunc("/healthz", app.healthHandler)

	addr := fmt.Sprintf(":%d", cfg.port)
	log.Printf("Starting %s server on %s (latency=%v, error-rate=%f)", cfg.version, addr, cfg.latency, cfg.errorRate)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (app *application) homeHandler(w http.ResponseWriter, r *http.Request) {
	// Simulate latency
	if app.config.latency > 0 {
		time.Sleep(app.config.latency)
	}

	// Simulate error rate
	if rand.Float64() < app.config.errorRate {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	response := UpstreamResponse{
		Version:   app.config.version,
		Latency:   int(app.config.latency / time.Millisecond),
		ErrorRate: app.config.errorRate,
		Method:    r.Method,
		Path:      r.URL.Path,
		User:      User{ID: 1, Name: "John Doe"},
	}
	err := json.NewEncoder(w).Encode(response)
	if err != nil {
		log.Printf("Error encoding JSON response: %v", err)
	}
}

func (app *application) healthHandler(w http.ResponseWriter, r *http.Request) {
	allowedMethods := []string{http.MethodGet, http.MethodHead}

	if !slices.Contains(allowedMethods, r.Method) {
		w.Header().Set("Allow", strings.Join(allowedMethods, ", "))
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	response := HealthResponse{Status: "ok"}
	err := json.NewEncoder(w).Encode(response)
	if err != nil {
		log.Printf("Error encoding JSON response: %v", err)
	}
}
