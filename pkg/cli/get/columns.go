package get

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/pkg/cli/internal/resources"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
)

func (l *GetOptions) selectColumns(spec string, explicit bool) error {
	if l.PrintFlags.Format() != tableFormat {
		if explicit || l.noHeaders {
			return fmt.Errorf("--columns and --no-headers require table output")
		}
		return nil
	}
	headers := resources.Types[l.resource].Headers
	fields := headers
	if explicit {
		fields = strings.Split(spec, ",")
	}
	l.columns = nil
	for _, name := range fields {
		name = strings.TrimSpace(name)
		index := slices.IndexFunc(headers, func(h string) bool { return strings.EqualFold(name, h) })
		if index < 0 {
			return fmt.Errorf("unknown %s column %q (available: %s)", l.resource, name, strings.Join(headers, ", "))
		}
		if slices.Contains(l.columns, index) {
			return fmt.Errorf("duplicate column %q", name)
		}
		l.columns = append(l.columns, index)
	}
	return nil
}

func completeColumns(_ *cobra.Command, args []string, token string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	prefix := token[:strings.LastIndex(token, ",")+1]
	used := strings.Split(strings.ToLower(prefix), ",")
	var matches []string
	for _, header := range resources.Types[resources.Singular(args[0])].Headers {
		name := strings.ToLower(header)
		if !slices.Contains(used, name) && strings.HasPrefix(prefix+name, token) {
			matches = append(matches, prefix+name)
		}
	}
	return matches, cobra.ShellCompDirectiveNoFileComp
}

var escapeCell = strings.NewReplacer("\t", "\\t", "\r", "\\r", "\n", "\\n", "\x1b", "\\e")

func (l *GetOptions) writeRow(out io.Writer, event string, row []string) error {
	fields := make([]string, 0, len(l.columns)+1)
	if event != "" {
		fields = append(fields, escapeCell.Replace(event))
	}
	for _, index := range l.columns {
		fields = append(fields, escapeCell.Replace(row[index]))
	}
	_, err := fmt.Fprintln(out, strings.Join(fields, "\t"))
	return err
}

func (l *GetOptions) printRows(result printer.ResourcePrinter, event string) error {
	headers, rows := result.TablePrint()
	out := l.Out
	// Flush a complete table once. Pipes and watch streams need immediate, stable delimiters.
	var table *tabwriter.Writer
	if !l.noHeaders && !l.Watch {
		table = tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		out = table
	}
	if event == "" {
		label := ""
		if l.Watch {
			label, event = "EVENT", "CURRENT"
		}
		if !l.noHeaders {
			for i, h := range headers {
				headers[i] = strings.ToUpper(h)
			}
			if err := l.writeRow(out, label, headers); err != nil {
				return err
			}
		}
	}
	for _, row := range rows {
		if err := l.writeRow(out, event, row); err != nil {
			return err
		}
	}
	if table != nil {
		return table.Flush()
	}
	return nil
}
