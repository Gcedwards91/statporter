package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

func TestHealthzOK(t *testing.T) {
	k8s := fake.NewSimpleClientset()
	s := New(k8s, "9800")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	s.healthz(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	if w.Body.String() != "ok\n" {
		t.Errorf("expected body %q, got %q", "ok\n", w.Body.String())
	}
}

// TestHealthzServiceUnavailable requires injecting a failing discovery client.
// The fake clientset's ServerVersion() always succeeds, so testing the 503 path
// would require refactoring Server to accept a discovery interface rather than
// a concrete *kubernetes.Clientset. Deferred to a future refactor.
