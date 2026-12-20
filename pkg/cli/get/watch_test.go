package get

import (
	"context"
	"strings"
	"testing"
)

func TestPrintWatchStreamRejectsInvalidEvents(t *testing.T) {
	for _, test := range []struct {
		name, frame, want string
	}{
		{
			name:  "invalid JSON",
			frame: `{"type":]}`,
			want:  "invalid character",
		},
		{
			name:  "invalid resource object",
			frame: `{"type":"MODIFIED","object":"unexpected"}`,
			want:  "decode watch object",
		},
		{
			name:  "server error",
			frame: `{"type":"ERROR","object":{"kind":"Status","message":"resource version expired","code":410}}`,
			want:  "watch server error",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := GetOptions{}
			err := options.printWatchStream(context.Background(), strings.NewReader(test.frame))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("printWatchStream returned %v, want an error containing %q", err, test.want)
			}
		})
	}
}
