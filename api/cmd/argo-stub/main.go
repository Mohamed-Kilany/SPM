// Command argo-stub is a deterministic, read-only Argo CD API double for the
// browser end-to-end gate.
//
// The real Argo CD control plane needs a privileged Kubernetes cluster. The E2E
// gate does not need a cluster: it needs SPM's real Argo CD client, delivery
// reconciler and delivery console to observe an Application whose sync and
// health status are stable. This server stores the Applications posted to it and
// reports every one as Synced/Healthy. A pinned spec.source.targetRevision is
// echoed as the sync revision; otherwise a deterministic revision is derived
// from the application name.
//
// It deliberately implements only the endpoints SPM uses:
//
//	GET  /healthz
//	GET  /api/version
//	POST /api/v1/applications?upsert=true
//	GET  /api/v1/applications
//	GET  /api/v1/applications/{name}
//	POST /api/v1/applications/{name}/status   (test-only drift simulation)
//
// The status endpoint is not part of Argo CD. It lets the browser gate move an
// Application to OutOfSync/Degraded and back without a real control plane, so
// SPM's drift and health evidence can be asserted end to end.
//
// It is not an Argo CD replacement and is only wired into
// docker-compose.test.yml under the `e2e` profile.
package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// stubRevisionEpoch keeps operation timestamps identical across runs so
	// assertions and diffs stay deterministic.
	stubRevisionEpoch = "2026-01-01T00:00:00Z"
	defaultListenPort = "8080"
)

// application is the subset of an Argo CD Application the double stores and
// returns. Spec is kept as raw JSON so an application round-trips unchanged.
type application struct {
	APIVersion string          `json:"apiVersion,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Metadata   metadata        `json:"metadata"`
	Spec       json.RawMessage `json:"spec,omitempty"`
	Status     status          `json:"status"`
}

type metadata struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

type status struct {
	Sync           syncStatus     `json:"sync"`
	Health         healthStatus   `json:"health"`
	OperationState operationState `json:"operationState"`
	Summary        summary        `json:"summary"`
	Resources      []resource     `json:"resources,omitempty"`
}

type resource struct {
	Group     string       `json:"group,omitempty"`
	Version   string       `json:"version,omitempty"`
	Kind      string       `json:"kind"`
	Namespace string       `json:"namespace,omitempty"`
	Name      string       `json:"name"`
	Status    string       `json:"status,omitempty"`
	Message   string       `json:"message,omitempty"`
	Health    healthStatus `json:"health,omitempty"`
}

type syncStatus struct {
	Status   string `json:"status"`
	Revision string `json:"revision"`
}

type healthStatus struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

type operationState struct {
	Phase      string     `json:"phase"`
	Message    string     `json:"message"`
	StartedAt  string     `json:"startedAt"`
	FinishedAt string     `json:"finishedAt"`
	SyncResult syncResult `json:"syncResult"`
}

type syncResult struct {
	Revision string `json:"revision"`
}

type summary struct {
	Images []string `json:"images"`
}

// store is the in-memory application registry. The double is single-replica, so
// process memory is the whole persistence layer.
type store struct {
	mu   sync.RWMutex
	apps map[string]application
}

func newStore() *store {
	return &store{apps: map[string]application{}}
}

// upsert stores an application and returns the enriched copy.
func (s *store) upsert(app application) application {
	app = enrich(app)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apps[app.Metadata.Name] = app
	return app
}

// setStatus applies a test-only status override, preserving the stored spec,
// labels and healthy baseline for fields the override does not name.
func (s *store) setStatus(name string, override status) (application, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.apps[name]
	if !ok {
		return application{}, false
	}
	if override.Sync.Status != "" {
		app.Status.Sync.Status = override.Sync.Status
	}
	if override.Sync.Revision != "" {
		app.Status.Sync.Revision = override.Sync.Revision
	}
	if override.Health.Status != "" {
		app.Status.Health.Status = override.Health.Status
	}
	app.Status.Health.Message = override.Health.Message
	if override.OperationState.Phase != "" {
		app.Status.OperationState.Phase = override.OperationState.Phase
	}
	if override.OperationState.Message != "" {
		app.Status.OperationState.Message = override.OperationState.Message
	}
	if override.Summary.Images != nil {
		app.Status.Summary.Images = override.Summary.Images
	}
	app.Status.Resources = override.Resources
	s.apps[name] = app
	return app, true
}

func (s *store) get(name string) (application, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	app, ok := s.apps[name]
	return app, ok
}

func (s *store) list() []application {
	s.mu.RLock()
	defer s.mu.RUnlock()
	apps := make([]application, 0, len(s.apps))
	for _, app := range s.apps {
		apps = append(apps, app)
	}
	sort.Slice(apps, func(i, j int) bool {
		return apps[i].Metadata.Name < apps[j].Metadata.Name
	})
	return apps
}

// enrich makes a posted application look like a successfully synced, healthy
// Argo CD Application. A pinned commit in spec.source.targetRevision is
// resolved to that commit, mirroring real Argo CD; otherwise the revision is a
// stable function of the name, so two reconciliations of the same app never
// disagree.
func enrich(app application) application {
	if strings.TrimSpace(app.APIVersion) == "" {
		app.APIVersion = "argoproj.io/v1alpha1"
	}
	if strings.TrimSpace(app.Kind) == "" {
		app.Kind = "Application"
	}
	if strings.TrimSpace(app.Metadata.Namespace) == "" {
		app.Metadata.Namespace = "argocd"
	}
	if app.Metadata.Labels == nil {
		app.Metadata.Labels = map[string]string{}
	}
	revision := revisionFromSpec(app.Spec)
	if revision == "" {
		revision = revisionFor(app.Metadata.Name)
	}
	app.Status.Sync.Status = "Synced"
	app.Status.Sync.Revision = revision
	app.Status.Health.Status = "Healthy"
	app.Status.Health.Message = "SPM E2E Argo CD API double"
	app.Status.OperationState.Phase = "Succeeded"
	app.Status.OperationState.Message = "successfully synced (SPM E2E Argo CD API double)"
	app.Status.OperationState.StartedAt = stubRevisionEpoch
	app.Status.OperationState.FinishedAt = stubRevisionEpoch
	app.Status.OperationState.SyncResult.Revision = revision
	if app.Status.Summary.Images == nil {
		app.Status.Summary.Images = []string{}
	}
	return app
}

// revisionFor returns a 40-character lowercase hexadecimal revision, matching
// the shape of a Git commit SHA so SPM's revision parsing follows its normal
// path.
func revisionFor(name string) string {
	sum := sha1.Sum([]byte("spm-argo-stub:" + name))
	return hex.EncodeToString(sum[:])
}

// revisionFromSpec returns the pinned commit SHA from spec.source.targetRevision
// when the Application tracks a specific commit, as Argo CD resolves it.
func revisionFromSpec(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var spec struct {
		Source struct {
			TargetRevision string `json:"targetRevision"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return ""
	}
	revision := strings.TrimSpace(spec.Source.TargetRevision)
	if len(revision) != 40 && len(revision) != 64 {
		return ""
	}
	for _, r := range revision {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return ""
		}
	}
	return strings.ToLower(revision)
}

// newHandler builds the HTTP surface. It is separated from main so tests can
// exercise the same routes with httptest.
func newHandler() http.Handler {
	s := newStore()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})

	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"Version":   "v3.5.6-spm-e2e",
			"BuildDate": stubRevisionEpoch,
			"GoVersion": "stub",
		})
	})

	mux.HandleFunc("POST /api/v1/applications", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var app application
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := decoder.Decode(&app); err != nil {
			writeError(w, http.StatusBadRequest, "invalid Application body: "+err.Error())
			return
		}
		if strings.TrimSpace(app.Metadata.Name) == "" {
			writeError(w, http.StatusBadRequest, "metadata.name is required")
			return
		}
		writeJSON(w, http.StatusOK, s.upsert(app))
	})

	mux.HandleFunc("GET /api/v1/applications", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"items": s.list()})
	})

	mux.HandleFunc("GET /api/v1/applications/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		app, ok := s.get(name)
		if !ok {
			writeError(w, http.StatusNotFound, "application "+name+" not found")
			return
		}
		writeJSON(w, http.StatusOK, app)
	})

	mux.HandleFunc("POST /api/v1/applications/{name}/status", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var override status
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := decoder.Decode(&override); err != nil {
			writeError(w, http.StatusBadRequest, "invalid status body: "+err.Error())
			return
		}
		app, ok := s.setStatus(r.PathValue("name"), override)
		if !ok {
			writeError(w, http.StatusNotFound, "application "+r.PathValue("name")+" not found")
			return
		}
		writeJSON(w, http.StatusOK, app)
	})

	return mux
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("argo-stub: encode response: %v", err)
	}
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]any{
		"error":   http.StatusText(code),
		"message": message,
		"code":    code,
	})
}

func listenAddr() string {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultListenPort
	}
	if strings.HasPrefix(port, ":") {
		return port
	}
	return ":" + port
}

func main() {
	server := &http.Server{
		Addr:              listenAddr(),
		Handler:           newHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("argo-stub: listening on %s", server.Addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("argo-stub: %v", err)
	}
}
