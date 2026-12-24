// Package metrics asks Prometheus or VictoriaMetrics for single values.
package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrNoData means that the query has no result.
var ErrNoData = errors.New("no data")

// Client asks the server at this URL.
type Client struct {
	url  string
	http *http.Client
}

// New returns a client.
func New(url string) *Client {
	return &Client{strings.TrimRight(url, "/"), &http.Client{Timeout: 10 * time.Second}}
}

// Value returns the current value of a query that has exactly one result.
func (c *Client) Value(ctx context.Context, query string) (float64, error) {
	body := strings.NewReader(url.Values{"query": {query}}.Encode())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/api/v1/query", body)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := c.http.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close() //nolint:errcheck // only read
	if response.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return 0, fmt.Errorf("HTTP %d: %s", response.StatusCode, text)
	}
	var answer struct {
		Data struct {
			Type   string          `json:"resultType"`
			Result json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return 0, err
	}
	var sample [2]any // time, value
	if answer.Data.Type == "scalar" {
		err = json.Unmarshal(answer.Data.Result, &sample)
	} else {
		var series []struct {
			Value [2]any `json:"value"`
		}
		err = json.Unmarshal(answer.Data.Result, &series)
		switch {
		case err != nil:
		case len(series) == 0:
			return 0, ErrNoData
		case len(series) > 1:
			return 0, fmt.Errorf("the query has %d results instead of one", len(series))
		default:
			sample = series[0].Value
		}
	}
	if err != nil {
		return 0, err
	}
	text, _ := sample[1].(string)
	return strconv.ParseFloat(text, 64)
}
