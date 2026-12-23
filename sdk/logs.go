package sdk

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LogOptions select logs: a Box, one Workload of a Box, or one Instance.
type LogOptions struct {
	Box      string
	Workload string // with Box
	Instance string // alone
	// Limit is the most lines per instance, the newest kept: 1 to 1000
	// (default 100).
	Limit int
	// Since leaves out lines older than this, at most 720h (default: no
	// limit). It is rounded up to a second.
	Since time.Duration
}

// Logs are recent log lines, oldest first.
type Logs struct {
	Instances []string  `json:"instances"` // the instances that were asked
	Lines     []LogLine `json:"items"`
	// Errors are the instances whose logs could not be read, for example
	// because their node is down. The other instances' lines are complete.
	Errors []LogError `json:"errors,omitempty"`
	// Truncated reports that a worker left out older lines to keep its
	// answer small.
	Truncated bool `json:"truncated,omitempty"`
}

// LogLine is one line of an instance's log.
type LogLine struct {
	Instance string `json:"instance"`
	Workload string `json:"workload"`
	Node     string `json:"node"`
	// Line is the whole line as recorded: "TIME STREAM: TEXT".
	Line string `json:"line"`
	// Time, Stream (stdout, stderr, or event for Kontiner's own notes) and
	// Text are the parts of Line. For a line in another form Text is all
	// of it.
	Time   time.Time `json:"-"`
	Stream string    `json:"-"`
	Text   string    `json:"-"`
}

// LogError is an instance whose logs could not be read.
type LogError struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	Message  string `json:"message"`
}

// Logs returns recent log lines of running and recently ended instances,
// read from the workers; no Loki is needed. It is ErrNotFound when there is
// no such instance. Check Logs.Errors: a node that is down is not an error
// of the call.
func (c *Client) Logs(ctx context.Context, o LogOptions) (*Logs, error) {
	q := url.Values{}
	switch {
	case o.Instance != "" && o.Box == "" && o.Workload == "":
		q.Set("instance", o.Instance)
	case o.Instance == "" && o.Box != "":
		q.Set("box", o.Box)
	default:
		return nil, fmt.Errorf("%w: LogOptions needs a Box, a Box and a Workload, or an Instance alone", ErrInvalid)
	}
	if o.Limit != 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	if o.Since != 0 {
		q.Set("since", ((o.Since + time.Second - 1) / time.Second * time.Second).String())
	}
	// The API finds a workload by its name in every Box, so ask for the Box
	// and keep the workload's instances.
	var keep []string
	if o.Workload != "" {
		all, err := c.ListInstances(ctx)
		if err != nil {
			return nil, err
		}
		for _, in := range all {
			if in.Box == o.Box && in.Workload == o.Workload {
				keep = append(keep, in.ID)
			}
		}
		if len(keep) == 0 {
			return nil, &APIError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("workload %s of box %s has no instances", o.Workload, o.Box)}
		}
	}
	var l Logs
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/logs?"+q.Encode(), nil, nil, &l); err != nil {
		return nil, err
	}
	if o.Workload != "" {
		other := func(id string) bool { return !slices.Contains(keep, id) }
		l.Instances = slices.DeleteFunc(l.Instances, other)
		l.Lines = slices.DeleteFunc(l.Lines, func(x LogLine) bool { return other(x.Instance) })
		l.Errors = slices.DeleteFunc(l.Errors, func(x LogError) bool { return other(x.Instance) })
	}
	for i := range l.Lines {
		l.Lines[i].split()
	}
	return &l, nil
}

func (l *LogLine) split() {
	l.Text = l.Line
	stamp, rest, _ := strings.Cut(l.Line, " ")
	stream, text, ok := strings.Cut(rest, ": ")
	t, err := time.Parse(time.RFC3339, stamp)
	if !ok || err != nil || strings.Contains(stream, " ") {
		return
	}
	l.Time, l.Stream, l.Text = t, stream, text
}
