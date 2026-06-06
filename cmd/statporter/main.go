package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsv1beta1 "k8s.io/metrics/pkg/client/clientset/versioned"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/Gcedwards91/statporter/internal/collector"
	"github.com/Gcedwards91/statporter/internal/server"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "run healthcheck and exit")
	flag.Parse()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9800"
	}

	if *healthcheck {
		resp, err := http.Get("http://localhost:" + port + "/healthz")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		os.Exit(0)
	}

	scrapeInterval := os.Getenv("SCRAPE_INTERVAL")
	if scrapeInterval == "" {
		scrapeInterval = "10"
	}
	intervalSecs, err := strconv.Atoi(scrapeInterval)
	if err != nil {
		log.Fatal("invalid SCRAPE_INTERVAL:", err)
	}
	interval := time.Duration(intervalSecs) * time.Second
	otelExporterEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")

	config, err := rest.InClusterConfig()
	if err != nil {
		config, err = clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
		if err != nil {
			log.Fatal("cannot build kubernetes config")
		}
	}

	k8sClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal("Cannot create kubernetes client:", err)
	}

	metricsClient, err := metricsv1beta1.NewForConfig(config)
	if err != nil {
		log.Fatal("Cannot create metrics client:", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		cancel()
	}()

	if otelExporterEndpoint != "" {
		tp, err := initTracer(ctx)
		if err != nil {
			log.Fatal("cannot init tracer:", err)
		}
		defer tp.Shutdown(ctx)
	}

	c := collector.New(k8sClient, metricsClient, interval)
	s := server.New(k8sClient, port)

	go c.Run(ctx)
	if err := s.ListenAndServe(); err != nil {
		log.Fatal("server error:", err)
	}

}

func initTracer(ctx context.Context) (*sdktrace.TracerProvider, error) {
	exporter, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceNameKey.String("statporter"),
		)),
	)
	otel.SetTracerProvider(tp)
	return tp, nil
}
