package server

import (
	"fmt"
	"net/http"

	"k8s.io/client-go/kubernetes"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	k8s  kubernetes.Interface
	port string
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if _, err := s.k8s.Discovery().ServerVersion(); err != nil {
		http.Error(w, "kubernetes api unavailable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

func (s *Server) ListenAndServe() error {
	http.Handle("/metrics", promhttp.Handler())
	http.HandleFunc("/healthz", s.healthz)

	return http.ListenAndServe(":"+s.port, nil)
}

func New(k8s kubernetes.Interface, port string) *Server {
	return &Server{k8s: k8s, port: port}
}
