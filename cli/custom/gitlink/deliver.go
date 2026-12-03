package gitlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"orq/cli/custom/auth"
)

const (
	deliverTimeout = 10 * time.Second
	maxDeliverBody = 1 << 20
)

type Delivery struct {
	Profile string          `json:"profile,omitempty"`
	Body    json.RawMessage `json:"body"`
}

func spawnDelivery(d Delivery) error {
	payload, err := json.Marshal(d)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "hook", "deliver")
	detachProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, writeErr := stdin.Write(payload)
	closeErr := stdin.Close()
	if err := cmd.Process.Release(); err != nil {
		return err
	}
	return errors.Join(writeErr, closeErr)
}

func spawnDetached(name string, env []string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

type SenderResolver func(profile string) (key, endpoint string)

func Deliver(ctx context.Context, in io.Reader, resolve SenderResolver) error {
	raw, err := io.ReadAll(io.LimitReader(in, maxDeliverBody))
	if err != nil {
		return err
	}
	var d Delivery
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	key, endpoint := resolve(d.Profile)
	if key == "" {
		return errors.New("no API key")
	}
	target, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(endpoint), "/") + "/v1/logs")
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" {
		return errors.New("invalid OTLP endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(d.Body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := auth.NewHTTPClient(deliverTimeout).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxDeliverBody))
	if res.StatusCode >= 300 {
		return errors.New(res.Status)
	}
	return nil
}
