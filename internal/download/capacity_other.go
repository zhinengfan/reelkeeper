//go:build !linux && !darwin

package download

import (
	"context"
	"errors"
)

type systemCapacity struct{}

func (systemCapacity) Check(context.Context, string, CapacityPolicy) (CapacityResult, error) {
	return CapacityResult{}, errors.New("download: free-space checking is unsupported on this platform")
}
