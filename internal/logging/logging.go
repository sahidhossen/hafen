// Package logging holds the zap options shared by the operator and the router.
package logging

import (
	"go.uber.org/zap/zapcore"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// Options returns production-style defaults: JSON lines, info level and
// RFC3339 timestamps, so log pipelines can parse them without configuration.
// Binding it to a flag set keeps the --zap-* flags, so --zap-devel or
// --zap-encoder=console switch back to human-readable output.
func Options() zap.Options {
	return zap.Options{
		TimeEncoder: zapcore.RFC3339TimeEncoder,
	}
}
