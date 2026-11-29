package otel

import "go.opentelemetry.io/otel/sdk/instrumentation"

func instrumentationScope() instrumentation.Scope {
	return instrumentation.Scope{Name: "github.com/Octophyn/graft"}
}
