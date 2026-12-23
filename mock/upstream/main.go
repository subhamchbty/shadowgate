// Command upstream is a configurable HTTP service for testing shadowgate. It answers every path with a small JSON
// document and can add latency, return errors, and inject differences (dropped fields, changed fields, a different
// status) into a share of its responses, so that the gateway's breakers and comparator have something to find.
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

	// Injected differences, so that a second version gives the gateway's comparator something to find.
	dropFields []string       // dotted paths removed from the response
	setFields  map[string]any // dotted paths set to a value
	status     int            // status code of the main endpoint
	bugRate    float64        // share of responses that get the differences above
}

type application struct {
	config config
}

// User is the nested object in each response.
type User struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// UpstreamResponse is the JSON document returned for every path except /healthz.
type UpstreamResponse struct {
	Version   string  `json:"version"`
	Latency   int     `json:"latency_ms"`
	ErrorRate float64 `json:"error_rate"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	User      User    `json:"user"`
}

// HealthResponse is the JSON document returned by /healthz.
type HealthResponse struct {
	Status string `json:"status"`
}

func main() {
	var cfg config

	flag.IntVar(&cfg.port, "port", 9001, "Port to run the server on")
	flag.StringVar(&cfg.version, "version", "v1", "Upstream version")
	flag.DurationVar(&cfg.latency, "latency", 0, "Artificial latency duration (e.g., 100ms, 1s)")
	flag.Float64Var(&cfg.errorRate, "error-rate", 0.0, "Artificial error rate (0.0 to 1.0)")
	dropFields := flag.String("drop-fields", "", "Comma-separated dotted paths to remove from the response, e.g. user.name")
	setFields := flag.String("set-fields", "", "Comma-separated path=value pairs to set in the response, e.g. user.id=2,user.role=admin (values are JSON when they parse, strings otherwise)")
	flag.IntVar(&cfg.status, "status", http.StatusOK, "Status code of the main endpoint")
	flag.Float64Var(&cfg.bugRate, "bug-rate", 1.0, "Share of responses that get -drop-fields, -set-fields and -status (0.0 to 1.0)")

	flag.Parse()

	if cfg.errorRate < 0.0 || cfg.errorRate > 1.0 {
		log.Fatalf("Invalid error rate: %f. Must be between 0.0 and 1.0", cfg.errorRate)
	}
	if cfg.bugRate < 0.0 || cfg.bugRate > 1.0 {
		log.Fatalf("Invalid bug rate: %f. Must be between 0.0 and 1.0", cfg.bugRate)
	}
	if cfg.status < 100 || cfg.status > 599 {
		log.Fatalf("Invalid status: %d. Must be between 100 and 599", cfg.status)
	}
	var err error
	cfg.dropFields = splitList(*dropFields)
	if cfg.setFields, err = parseSetFields(*setFields); err != nil {
		log.Fatal(err)
	}

	app := &application{config: cfg}

	mux := http.NewServeMux()

	mux.HandleFunc("/", app.homeHandler)
	mux.HandleFunc("/healthz", app.healthHandler)

	addr := fmt.Sprintf(":%d", cfg.port)
	log.Printf("Starting %s server on %s (latency=%v, error-rate=%f)", cfg.version, addr, cfg.latency, cfg.errorRate)
	if cfg.hasBugs() {
		log.Printf("Injecting differences into %.0f%% of responses: drop %v, set %v, status %d", cfg.bugRate*100, cfg.dropFields, cfg.setFields, cfg.status)
	}
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (app *application) homeHandler(w http.ResponseWriter, r *http.Request) {
	// Simulated latency
	if app.config.latency > 0 {
		time.Sleep(app.config.latency)
	}

	// Simulated failures
	if rand.Float64() < app.config.errorRate {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	response := UpstreamResponse{
		Version:   app.config.version,
		Latency:   int(app.config.latency / time.Millisecond),
		ErrorRate: app.config.errorRate,
		Method:    r.Method,
		Path:      r.URL.Path,
		User:      User{ID: 1, Name: "John Doe"},
	}

	status := http.StatusOK
	var body any = response
	if app.config.hasBugs() && rand.Float64() < app.config.bugRate {
		status = app.config.status
		mutated, err := app.config.mutate(response)
		if err != nil {
			log.Printf("Error injecting differences: %v", err)
		} else {
			body = mutated
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("Error encoding JSON response: %v", err)
	}
}

func (c config) hasBugs() bool {
	return len(c.dropFields) > 0 || len(c.setFields) > 0 || c.status != http.StatusOK
}

// mutate returns v as a generic JSON object with the configured fields dropped and set.
func (c config) mutate(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, err
	}
	for _, path := range c.dropFields {
		dropField(obj, strings.Split(path, "."))
	}
	for path, value := range c.setFields {
		setField(obj, strings.Split(path, "."), value)
	}
	return obj, nil
}

// dropField removes the field at path; a path that does not exist is ignored.
func dropField(obj map[string]any, path []string) {
	for _, key := range path[:len(path)-1] {
		next, ok := obj[key].(map[string]any)
		if !ok {
			return
		}
		obj = next
	}
	delete(obj, path[len(path)-1])
}

// setField sets the field at path, creating objects on the way (and replacing a non-object in the way).
func setField(obj map[string]any, path []string, value any) {
	for _, key := range path[:len(path)-1] {
		next, ok := obj[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			obj[key] = next
		}
		obj = next
	}
	obj[path[len(path)-1]] = value
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// parseSetFields parses "a.b=1,c=text" into paths and values. A value that is valid JSON is used as such, so
// numbers, booleans, null and quoted strings keep their type; anything else is a string.
func parseSetFields(s string) (map[string]any, error) {
	fields := map[string]any{}
	for _, pair := range splitList(s) {
		path, raw, ok := strings.Cut(pair, "=")
		if !ok || path == "" || slices.Contains(strings.Split(path, "."), "") {
			return nil, fmt.Errorf("invalid -set-fields entry %q: want path=value", pair)
		}
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			value = raw
		}
		fields[path] = value
	}
	return fields, nil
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
