// Package firecracker communicates with the Firecracker host API.
package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

const (
	requestTimeout       = 10 * time.Second
	maxAPIErrorBodyBytes = 64 << 10
)

var (
	ErrInvalidSocketPath = errors.New("invalid Firecracker API socket path")
	ErrInvalidEndpoint   = errors.New("invalid Firecracker API endpoint")
)

// APIError reports a non-successful response from Firecracker.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	message := strings.TrimSpace(e.Body)
	if message == "" {
		return fmt.Sprintf("Firecracker API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("Firecracker API returned HTTP %d: %s", e.StatusCode, message)
}

// Client sends JSON requests to one Firecracker process over its Unix socket.
type Client struct {
	httpClient *http.Client
}

// NewClient constructs a client pinned to an absolute Unix-socket path.
func NewClient(socketPath string) (*Client, error) {
	if strings.TrimSpace(socketPath) == "" || !filepath.IsAbs(socketPath) {
		return nil, ErrInvalidSocketPath
	}

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}

	return &Client{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
		},
	}, nil
}

// Put sends one JSON PUT request to a Firecracker API endpoint.
func (c *Client) Put(ctx context.Context, endpoint string, value any) error {
	if !strings.HasPrefix(endpoint, "/") || strings.HasPrefix(endpoint, "//") {
		return ErrInvalidEndpoint
	}

	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode Firecracker request: %w", err)
	}
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPut,
		"http://firecracker"+endpoint,
		bytes.NewReader(body),
	)
	if err != nil {
		return fmt.Errorf("build Firecracker request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("call Firecracker API: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil
	}

	errorBody, readErr := io.ReadAll(io.LimitReader(response.Body, maxAPIErrorBodyBytes))
	if readErr != nil {
		return fmt.Errorf("read Firecracker API error: %w", readErr)
	}
	return &APIError{StatusCode: response.StatusCode, Body: string(errorBody)}
}

// CloseIdleConnections releases sockets held by the HTTP transport.
func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}
