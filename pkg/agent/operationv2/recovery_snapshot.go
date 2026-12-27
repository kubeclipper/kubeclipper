package operationv2

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"

	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func RecoverySnapshotReader(client *http.Client, endpoint string) func(context.Context, string) (io.ReadCloser, error) {
	return func(ctx context.Context, task string) (io.ReadCloser, error) {
		base, err := url.Parse(endpoint)
		if err != nil || base.Scheme != "https" || base.User != nil {
			return nil, fmt.Errorf("recovery snapshots require the authenticated HTTPS endpoint")
		}
		address := base.JoinPath("/api", operations.SchemeGroupVersion.String(),
			"operationtasks", url.PathEscape(task), "recovery-snapshot").String()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
		if err != nil {
			return nil, fmt.Errorf("invalid recovery snapshot request")
		}
		req.Header.Set("Accept", "application/octet-stream, application/json")
		response, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("recovery snapshot request failed")
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("recovery snapshot request rejected (HTTP %d)", response.StatusCode)
		}
		return &recoveryResponse{response: response}, nil
	}
}

type recoveryResponse struct{ response *http.Response }

func (r *recoveryResponse) Read(p []byte) (int, error) {
	n, err := r.response.Body.Read(p)
	if err == io.EOF && r.response.Trailer.Get(operations.RecoverySnapshotCompleteHeader) != "yes" {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (r *recoveryResponse) Close() error { return r.response.Body.Close() }
