package files

import (
	"context"
	"fmt"
	"os"

	"github.com/hapyco/dygo/pkg/dygo"
)

type cleanupPayload struct {
	StorageKey string `json:"storage-key"`
	Path       string `json:"path,omitempty"`
}

var cleanupJob = dygo.NewTypedJob[cleanupPayload](coreApp, "delete-file-blob")

// RegisterCleanupJob registers post-commit cleanup for the local storage driver.
func RegisterCleanupJob(registry dygo.JobRegistry) error {
	return cleanupJob.Register(registry, func(ctx context.Context, _ dygo.JobExecution, payload cleanupPayload) error {
		if payload.Path == "" {
			return fmt.Errorf("file cleanup payload is invalid")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(payload.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove file blob: %w", err)
		}
		return nil
	})
}
