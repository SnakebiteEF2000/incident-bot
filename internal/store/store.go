// Package store keeps the state in a JSON file, or in a Kubernetes ConfigMap so that no volume is needed.
package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	key            = "state.json"
)

// File is a state file.
type File string

// Load returns an empty state if there is no file yet.
func (f File) Load(context.Context) (*incident.State, error) {
	content, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return incident.NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	return decode(content)
}

// Save replaces the file in one step.
func (f File) Save(_ context.Context, state []byte) error {
	tmp := string(f) + ".tmp"
	if err := os.WriteFile(tmp, state, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, string(f))
}

// ConfigMap is a ConfigMap in the namespace the bot runs in.
type ConfigMap struct {
	url  string // of the collection
	name string
	dir  string
	http http.Client
}

// NewConfigMap uses the pod's service account. It needs get and patch on the ConfigMap, and create.
func NewConfigMap(name string) (*ConfigMap, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return nil, errors.New("state.configmap only works inside Kubernetes")
	}
	return newConfigMap(name, "https://"+net.JoinHostPort(host, port), serviceAccount)
}

func newConfigMap(name, api, dir string) (*ConfigMap, error) {
	namespace, err := os.ReadFile(filepath.Join(dir, "namespace")) //nolint:gosec // a fixed path
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt")) //nolint:gosec // a fixed path
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in the service account's ca.crt")
	}
	return &ConfigMap{
		url:  fmt.Sprintf("%s/api/v1/namespaces/%s/configmaps", api, strings.TrimSpace(string(namespace))),
		name: name,
		dir:  dir,
		http: http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// Load returns an empty state if there is no ConfigMap yet.
func (c *ConfigMap) Load(ctx context.Context) (*incident.State, error) {
	var found struct {
		Data map[string]string `json:"data"`
	}
	status, err := c.do(ctx, http.MethodGet, c.url+"/"+c.name, "", nil, &found)
	if status == http.StatusNotFound || (err == nil && found.Data[key] == "") {
		return incident.NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	return decode([]byte(found.Data[key]))
}

// Save changes the ConfigMap, or creates it the first time.
func (c *ConfigMap) Save(ctx context.Context, state []byte) error {
	data := map[string]string{key: string(state)}
	status, err := c.do(ctx, http.MethodPatch, c.url+"/"+c.name, "application/merge-patch+json", map[string]any{"data": data}, nil)
	if status != http.StatusNotFound {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, c.url, "application/json", map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]string{"name": c.name}, "data": data,
	}, nil)
	return err
}

func (c *ConfigMap) do(ctx context.Context, method, url, contentType string, body, answer any) (int, error) {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, url, content)
	if err != nil {
		return 0, err
	}
	token, err := os.ReadFile(filepath.Join(c.dir, "token")) // each time: Kubernetes rotates it
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close() //nolint:errcheck // only read
	if response.StatusCode/100 != 2 {
		text, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return response.StatusCode, fmt.Errorf("kubernetes: HTTP %d: %s", response.StatusCode, text)
	}
	if answer == nil {
		return response.StatusCode, nil
	}
	return response.StatusCode, json.NewDecoder(response.Body).Decode(answer)
}

func decode(content []byte) (*incident.State, error) {
	state := incident.NewState()
	if err := json.Unmarshal(content, state); err != nil {
		return nil, fmt.Errorf("the stored state is damaged: %w", err)
	}
	return state, nil
}
