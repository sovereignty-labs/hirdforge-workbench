package agent

import "context"

// A degrade is anything the loop did instead of what was asked, to keep
// going: retried a dropped connection, dropped history to fit the window,
// refused a tool call it could not parse. Each is logged (LogJSON); a host
// that keeps a durable event log also wants them there, where the operator
// reads what a turn did. The sink rides on the context so the places that
// degrade — some of which have no Deps in reach — need no new plumbing.

type degradeSinkKey struct{}

// DegradeSink receives a degrade's kind (a stable snake_case name) and its
// fields. Fields never carry credentials.
type DegradeSink func(kind string, fields map[string]interface{})

// WithDegradeSink returns a context whose loop degrades are also sent to sink.
func WithDegradeSink(ctx context.Context, sink DegradeSink) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, degradeSinkKey{}, sink)
}

// noteDegrade reports a degrade to the context's sink, if it has one.
func noteDegrade(ctx context.Context, kind string, fields map[string]interface{}) {
	if ctx == nil {
		return
	}
	if sink, ok := ctx.Value(degradeSinkKey{}).(DegradeSink); ok && sink != nil {
		sink(kind, fields)
	}
}
