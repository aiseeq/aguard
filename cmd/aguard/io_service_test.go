package main

import (
	"context"
	"testing"
)

func testIOService(t *testing.T, a *app) *ioService {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return newIOService(ctx, a)
}
