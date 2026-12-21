package modelprovider

import "context"

// AdmissionCallback is invoked after a provider transport has acquired its
// outbound-request admission slot and immediately before dispatching work.
// The callback may return an error to stop dispatch before the request is sent.
type AdmissionCallback func(context.Context) error

type admissionCallbackContextKey struct{}

// WithAdmissionCallback attaches a transport admission callback to ctx.
// Capability services use this to record durable dispatch state only after
// shared provider admission succeeds.
func WithAdmissionCallback(ctx context.Context, callback AdmissionCallback) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if callback == nil {
		return ctx
	}
	return context.WithValue(ctx, admissionCallbackContextKey{}, callback)
}

type admissionPayloadProtectionKey struct{}

// WithAdmissionPayloadProtection marks evidence-bearing provider work whose
// plaintext diagnostics must not be recorded unless transport dispatch occurs.
func WithAdmissionPayloadProtection(ctx context.Context) context.Context {
	return context.WithValue(ctx, admissionPayloadProtectionKey{}, true)
}

// AdmissionPayloadProtection reports whether pre-dispatch bodies are private.
func AdmissionPayloadProtection(ctx context.Context) bool {
	enabled, _ := ctx.Value(admissionPayloadProtectionKey{}).(bool)
	return enabled
}

// AdmissionCallbackFromContext lets a nested guard retain the original
// callback and invoke it with the transport attempt's context.
func AdmissionCallbackFromContext(ctx context.Context) AdmissionCallback {
	if ctx == nil {
		return nil
	}
	callback, _ := ctx.Value(admissionCallbackContextKey{}).(AdmissionCallback)
	return callback
}

// NotifyAdmission invokes the callback attached to ctx, if any.
func NotifyAdmission(ctx context.Context) error {
	if callback := AdmissionCallbackFromContext(ctx); callback != nil {
		return callback(ctx)
	}
	return nil
}

type embeddingUsageKey struct{}

// WithEmbeddingUsage attaches a per-response observer to the admitted batch.
func WithEmbeddingUsage(ctx context.Context, record func(context.Context, int64) error) context.Context {
	return context.WithValue(ctx, embeddingUsageKey{}, record)
}

// NotifyEmbeddingUsage leaves missing or unusable counts unpriced.
func NotifyEmbeddingUsage(ctx context.Context, tokens int64) error {
	record, _ := ctx.Value(embeddingUsageKey{}).(func(context.Context, int64) error)
	if tokens > 0 && record != nil {
		return record(ctx, tokens)
	}
	return nil
}
