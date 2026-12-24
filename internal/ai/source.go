package ai

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	maxSeries  = 20
	maxPoints  = 40
	maxMinutes = 7 * 24 * 60
	maxLogTime = 24 * 60
	maxLines   = 50
	maxLine    = 400
	maxResult  = 8000 // characters of one lookup
	maxBytes   = 8 << 20
)

// source reads metrics and logs. It only knows the paths for queries.
type source struct {
	metricsURL string
	logsURL    string
	http       *http.Client
	now        func() time.Time
}

func newSource(metricsURL, logsURL string) source {
	return source{strings.TrimRight(metricsURL, "/"), strings.TrimRight(logsURL, "/"), &http.Client{Timeout: 20 * time.Second}, time.Now}
}

func (s source) metrics(ctx context.Context, in metricsInput) (string, error) {
	now := s.now()
	form, path := url.Values{"query": {in.Query}}, "/api/v1/query"
	if in.Minutes > 0 {
		length := time.Duration(min(in.Minutes, maxMinutes)) * time.Minute
		form.Set("start", strconv.FormatInt(now.Add(-length).Unix(), 10))
		form.Set("end", strconv.FormatInt(now.Unix(), 10))
		form.Set("step", strconv.Itoa(max(15, int(length.Seconds())/maxPoints)))
		path += "_range"
	} else {
		form.Set("time", strconv.FormatInt(now.Unix(), 10))
	}
	body, err := s.post(ctx, s.metricsURL+path, form)
	if err != nil {
		return "", err
	}
	defer body.Close() //nolint:errcheck // only read
	var answer struct {
		Data struct {
			Result json.RawMessage `json:"result"`
			Type   string          `json:"resultType"`
		} `json:"data"`
	}
	if err := json.NewDecoder(body).Decode(&answer); err != nil {
		return "", err
	}
	if answer.Data.Type != "vector" && answer.Data.Type != "matrix" {
		return clean(string(answer.Data.Result)), nil
	}
	var series []struct {
		Metric map[string]string    `json:"metric"`
		Value  [2]json.RawMessage   `json:"value"`
		Values [][2]json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(answer.Data.Result, &series); err != nil {
		return "", err
	}
	if len(series) == 0 {
		return "No data.", nil
	}
	var b strings.Builder
	for i, one := range series {
		if i == maxSeries {
			fmt.Fprintf(&b, "… %d more series; aggregate or filter to see them\n", len(series)-maxSeries)
			break
		}
		b.WriteString(labels(one.Metric) + ":")
		if len(one.Values) == 0 {
			b.WriteString(" " + unquote(one.Value[1]))
		}
		for _, v := range one.Values {
			seconds, _ := strconv.ParseFloat(string(v[0]), 64)
			b.WriteString(" " + time.Unix(int64(seconds), 0).UTC().Format("15:04") + "=" + unquote(v[1]))
		}
		b.WriteString("\n")
	}
	return clean(b.String()), nil
}

func (s source) logs(ctx context.Context, in logsInput) (string, error) {
	now := s.now()
	limit := min(cmp.Or(max(in.Limit, 0), 20), maxLines)
	length := time.Duration(min(max(in.Minutes, 1), maxLogTime)) * time.Minute
	body, err := s.post(ctx, s.logsURL+"/select/logsql/query", url.Values{
		"query": {in.Query}, "limit": {strconv.Itoa(limit)},
		"start": {now.Add(-length).UTC().Format(time.RFC3339)}, "end": {now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return "", err
	}
	defer body.Close() //nolint:errcheck // only read
	var lines []string
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, maxBytes)
	for scanner.Scan() {
		var fields map[string]string
		if err := json.Unmarshal(scanner.Bytes(), &fields); err != nil {
			return "", err
		}
		lines = append(lines, logLine(fields))
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "No log lines.", nil
	}
	slices.Sort(lines) // by time
	return clean(strings.Join(lines, "\n")), nil
}

// logLine keeps the time, where the line comes from and the message. A query that computes something has no message.
func logLine(fields map[string]string) string {
	if fields["_msg"] == "" {
		return labels(fields)
	}
	return incident.Cut(fields["_time"]+" "+fields["_stream"]+" "+fields["_msg"], maxLine)
}

func (s source) post(ctx context.Context, address string, form url.Values) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := s.http.Do(request)
	if err != nil {
		return nil, errors.New("the server can't be reached right now")
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close() //nolint:errcheck // only read
		text, _ := io.ReadAll(io.LimitReader(response.Body, 500))
		return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, clean(string(text))) // usually a mistake in the query
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(response.Body, maxBytes), response.Body}, nil
}

func labels(all map[string]string) string {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(all)) {
		parts = append(parts, name+"="+strconv.Quote(all[name]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func unquote(raw json.RawMessage) string { return strings.Trim(string(raw), `"`) }

var secrets = []*regexp.Regexp{
	regexp.MustCompile(`(?i)((?:password|passwd|secret|token|api[-_]?key|credentials?)["']?\s*[=:]\s*["']?)[^\s"',;&]+`),
	regexp.MustCompile(`(?i)((?:bearer|basic)\s+)[a-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(://[^/\s:@]+:)[^@\s/]+`),             // user:password@ in a URL
	regexp.MustCompile(`()eyJ[\w-]{10,}\.[\w-]{10,}\.[\w-]+`), // JWT
	regexp.MustCompile(`()\bsk-ant-[\w-]+`),
	regexp.MustCompile(`(/api/webhooks/\d+/)[\w-]+`),
}

// clean removes what looks like a secret, as far as that can be recognised, and shortens the text.
func clean(text string) string {
	for _, pattern := range secrets {
		text = pattern.ReplaceAllString(text, "${1}[removed]")
	}
	return incident.Cut(text, maxResult)
}
