package v1

import (
	"fmt"
	"strconv"
	"time"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

// parseOperationTimeout returns decimal seconds suitable for both plan
// identity and Kubernetes labels, regardless of the input spelling.
func parseOperationTimeout(raw string) (string, error) {
	if raw == "" {
		raw = corev1.DefaultOperationTimeoutSecs
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	const minSeconds = int64(operations.MinOperationTimeout / time.Second)
	const maxSeconds = int64(operations.MaxOperationTimeout / time.Second)
	if err != nil || seconds < minSeconds || seconds > maxSeconds {
		return "", fmt.Errorf("invalid operation timeout %q: must be between %d and %d seconds", raw, minSeconds, maxSeconds)
	}
	return strconv.FormatInt(seconds, 10), nil
}

func validateOperationTimeout(raw string) error {
	_, err := parseOperationTimeout(raw)
	return err
}
