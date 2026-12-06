// Package config loads the hello service configuration from the environment.
package config

import "github.com/siavashbnd/jslmport/shared/go/env"

type Config struct {
	ServiceName  string
	Version      string
	Environment  string
	HTTPAddr     string
	LogLevel     string
	OTLPEndpoint string
	SampleRatio  float64
}

func Load() Config {
	return Config{
		ServiceName:  "hello-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8100"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),
	}
}
