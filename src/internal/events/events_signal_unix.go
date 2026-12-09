//go:build !windows
// +build !windows

package events

import (
	"context"
	"syscall"

	"github.com/Gerardsc/corso/src/pkg/logger"
	"github.com/armon/go-metrics"
)

func signalDump(ctx context.Context) {
	if err := syscall.Kill(syscall.Getpid(), metrics.DefaultSignal); err != nil {
		logger.CtxErr(ctx, err).Error("metrics interval signal")
	}
}
