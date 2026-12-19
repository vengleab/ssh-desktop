package app

import (
	"context"
	"time"

	"davish/internal/container"
)

// ListContainers asks a container runtime on this computer ("docker",
// "sandbox" or "sbx") which containers or sandboxes are running, for the
// server dialog to offer.
func (a *App) ListContainers(kind string) ([]container.Info, error) {
	if err := a.lock.Check(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	return container.List(ctx, container.Kind(kind))
}
