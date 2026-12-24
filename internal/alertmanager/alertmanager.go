// Package alertmanager reads Alertmanager's webhook payload and uses its v2 API for alerts and silences.
package alertmanager

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const maxText = 500

// ParseWebhook returns the alerts that fire and the fingerprints of those that are resolved.
func ParseWebhook(body io.Reader) (firing []*incident.Alert, resolved []string, err error) {
	var payload struct {
		Alerts []struct {
			Status      string            `json:"status"`
			Fingerprint string            `json:"fingerprint"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
			StartsAt    time.Time         `json:"startsAt"`
		} `json:"alerts"`
	}
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		return nil, nil, err
	}
	if len(payload.Alerts) == 0 {
		return nil, nil, errors.New("no alerts in the payload")
	}
	for _, a := range payload.Alerts {
		switch {
		case a.Fingerprint == "":
			return nil, nil, errors.New("an alert has no fingerprint")
		case a.Status == "resolved":
			resolved = append(resolved, a.Fingerprint)
		case a.Status == "firing":
			name := cmp.Or(a.Labels["alertname"], "unnamed alert")
			firing = append(firing, &incident.Alert{
				Fingerprint: a.Fingerprint,
				Name:        name,
				Severity:    cmp.Or(a.Labels["severity"], "warning"),
				Labels:      a.Labels,
				Summary:     incident.Cut(cmp.Or(a.Annotations["summary"], name), maxText),
				Description: incident.Cut(a.Annotations["description"], maxText),
				StartsAt:    a.StartsAt,
			})
		default:
			return nil, nil, fmt.Errorf("unknown alert status %q", a.Status)
		}
	}
	return firing, resolved, nil
}

// Client talks to one Alertmanager.
type Client struct {
	api  string
	http http.Client
}

// New returns a client for the Alertmanager at this URL.
func New(baseURL string) *Client {
	return &Client{api: baseURL + "/api/v2", http: http.Client{Timeout: 10 * time.Second}}
}

// Fingerprints returns all alerts that Alertmanager has, silenced or not.
func (c *Client) Fingerprints(ctx context.Context) (map[string]bool, error) {
	var alerts []struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := c.do(ctx, http.MethodGet, "/alerts", nil, &alerts); err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(alerts))
	for _, a := range alerts {
		found[a.Fingerprint] = true
	}
	return found, nil
}

// Silences returns the state ("active", "pending" or "expired") of every silence by its ID.
func (c *Client) Silences(ctx context.Context) (map[string]string, error) {
	var silences []struct {
		ID     string `json:"id"`
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/silences", nil, &silences); err != nil {
		return nil, err
	}
	found := make(map[string]string, len(silences))
	for _, s := range silences {
		found[s.ID] = s.Status.State
	}
	return found, nil
}

// PutSilence creates the silence, or changes the one with its ID, and returns the ID that is valid from now on.
func (c *Client) PutSilence(ctx context.Context, s incident.Silence, start time.Time) (string, error) {
	body := map[string]any{
		"matchers": s.Matchers, "startsAt": start.UTC(), "endsAt": s.EndsAt.UTC(), "createdBy": s.CreatedBy, "comment": s.Comment,
	}
	if s.ID != "" {
		body["id"] = s.ID
	}
	var answer struct {
		SilenceID string `json:"silenceID"`
	}
	err := c.do(ctx, http.MethodPost, "/silences", body, &answer)
	return answer.SilenceID, err
}

// ExpireSilence ends a silence. One that no longer exists is fine.
func (c *Client) ExpireSilence(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/silence/"+url.PathEscape(id), nil, nil)
	if status, ok := errors.AsType[statusError](err); ok && status.code == http.StatusNotFound {
		return nil
	}
	return err
}

type statusError struct {
	code int
	text string
}

func (e statusError) Error() string { return fmt.Sprintf("alertmanager: HTTP %d: %s", e.code, e.text) }

func (c *Client) do(ctx context.Context, method, path string, body, answer any) error {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.api+path, content)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck // only read
	if response.StatusCode/100 != 2 {
		text, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return statusError{response.StatusCode, string(bytes.TrimSpace(text))}
	}
	if answer == nil {
		return nil
	}
	return json.NewDecoder(response.Body).Decode(answer)
}
