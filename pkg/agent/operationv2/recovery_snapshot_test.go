package operationv2

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func TestRecoverySnapshotReaderRequiresCompletionTrailer(t *testing.T) {
	for _, complete := range []bool{false, true} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/api/operations.kubeclipper.io/v1alpha1/operationtasks/test-task/recovery-snapshot" {
				t.Errorf("unexpected snapshot request %s", req.URL.Path)
			}
			w.Header().Set("Trailer", operations.RecoverySnapshotCompleteHeader)
			if _, err := io.WriteString(w, "fixture"); err != nil {
				t.Error(err)
			}
			if complete {
				w.Header().Set(operations.RecoverySnapshotCompleteHeader, "yes")
			}
		}))
		reader := RecoverySnapshotReader(server.Client(), server.URL)
		body, err := reader(t.Context(), "test-task")
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		content, err := io.ReadAll(body)
		body.Close()
		server.Close()
		if string(content) != "fixture" || (complete && err != nil) || (!complete && !errors.Is(err, io.ErrUnexpectedEOF)) {
			t.Fatalf("completion=%t content=%q err=%v", complete, content, err)
		}
	}
}
