package get

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/cli/internal/resources"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

type objectVersion struct {
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

var errExpired = errors.New("watch resource version expired")

func (l *GetOptions) trackSnapshot(r resources.Resource, result printer.ResourcePrinter) {
	version, objects := r.Snapshot(result)
	l.revision = version
	l.versions = make(map[string]objectVersion, len(objects))
	for _, obj := range objects {
		l.versions[obj.GetName()] = objectVersion{string(obj.GetUID()), obj.GetResourceVersion()}
		if l.name != "" && version == "" {
			l.revision = obj.GetResourceVersion()
		}
	}
}

func (l *GetOptions) replayed(event, name string, v objectVersion) bool {
	if l.versions == nil {
		return false
	}
	if v.ResourceVersion != "" {
		l.revision = v.ResourceVersion
	}
	if event == "DELETED" {
		delete(l.versions, name)
		return false
	}
	previous := l.versions[name]
	l.versions[name] = v
	return event == "ADDED" && v.ResourceVersion != "" && v == previous
}

func (l *GetOptions) watch(ctx context.Context, path string, q *query.Query) error {
	if l.name != "" {
		q.FieldSelector = "metadata.name=" + l.name
	}
	for {
		q.Watch = true
		q.ResourceVersion = l.revision
		body, err := l.client.StreamList(ctx, path, kc.Queries(*q))
		if err == nil {
			err = l.printWatchStream(ctx, body)
			_ = body.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		var status *apierror.StatusError
		if errors.Is(err, errExpired) || (errors.As(err, &status) && status.Code == 410) {
			fmt.Fprintln(l.ErrOut, "watch version expired, refreshing current state...")
			if refreshErr := l.refresh(ctx, q); refreshErr != nil {
				return refreshErr
			}
		} else if !errors.Is(err, io.EOF) {
			return err
		} else {
			fmt.Fprintln(l.ErrOut, "watch stream ended, reconnecting...")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

// A compacted history cannot be replayed. Print a fresh snapshot and resume there.
func (l *GetOptions) refresh(ctx context.Context, q *query.Query) error {
	r := resources.Types[l.resource]
	q.Watch, q.ResourceVersion = false, ""
	result, err := r.List(l.client, ctx, kc.Queries(*q))
	if err != nil {
		return err
	}
	l.trackSnapshot(r, result)
	if l.PrintFlags.Format() == tableFormat {
		return l.printRows(result, "")
	}
	if l.PrintFlags.Format() == "yaml" {
		if _, err := fmt.Fprintln(l.Out, "---"); err != nil {
			return err
		}
	}
	return l.PrintFlags.PrintList(result, l.Out)
}

type watchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

func (l *GetOptions) printWatchStream(ctx context.Context, body io.Reader) error {
	decoder := json.NewDecoder(body)
	for {
		var event watchEvent
		if err := decoder.Decode(&event); err != nil {
			return err
		}
		if event.Type == "ERROR" {
			var status struct {
				Code int `json:"code"`
			}
			if json.Unmarshal(event.Object, &status) == nil && status.Code == 410 {
				return fmt.Errorf("watch server error: %w", errExpired)
			}
			return fmt.Errorf("watch server error: %s", event.Object)
		}
		var object struct {
			Metadata struct {
				Name string `json:"name"`
				objectVersion
			} `json:"metadata"`
		}
		if err := json.Unmarshal(event.Object, &object); err != nil {
			return fmt.Errorf("decode watch object: %w", err)
		}
		m := object.Metadata
		if event.Type == "BOOKMARK" {
			l.revision = m.ResourceVersion
			continue
		}
		if m.Name == "" || (l.name != "" && m.Name != l.name) {
			continue
		}
		if event.Type == "" {
			return fmt.Errorf("missing watch event type")
		}
		if l.replayed(event.Type, m.Name, m.objectVersion) {
			continue
		}
		if err := l.emit(event); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (l *GetOptions) emit(event watchEvent) error {
	if l.PrintFlags.Format() == tableFormat {
		result, err := resources.Types[l.resource].Event(event.Object)
		if err != nil {
			return fmt.Errorf("decode watch object: %w", err)
		}
		if printErr := l.printRows(result, event.Type); printErr != nil {
			return printErr
		}
	} else {
		if l.PrintFlags.Format() == "yaml" {
			if _, err := fmt.Fprintln(l.Out, "---"); err != nil {
				return err
			}
		}
		if err := l.PrintFlags.PrintData(event, l.Out); err != nil {
			return err
		}
	}

	return nil
}
