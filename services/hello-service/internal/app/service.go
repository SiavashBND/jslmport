// Package app holds the use cases of the hello service.
package app

import (
	"context"
	"log/slog"

	"github.com/siavashbnd/jslmport/services/hello-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
)

type Service struct{ Log *slog.Logger }

// Greet runs the greeting use case inside its own span so that the trace
// shows gateway -> HTTP handler -> use case.
func (s *Service) Greet(ctx context.Context, name string) (domain.Greeting, error) {
	ctx, span := otelx.Tracer("hello-service/app").Start(ctx, "app.Greet")
	defer span.End()
	g, err := domain.Greet(name)
	if err == nil {
		s.Log.InfoContext(ctx, "greeting generated")
	}
	return g, err
}
