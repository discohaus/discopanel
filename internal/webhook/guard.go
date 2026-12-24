package webhook

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/discohaus/discopanel/internal/netguard"
)

// Disable keep-alives so every delivery rechecks resolved IPs
var guardedTransport = netguard.NewTransport(false)

// Validates that webhook URL uses http or https
func CheckURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid webhook url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("webhook url must use http or https, got %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("webhook url has no host")
	}
	return nil
}

// Reports whether webhook URL explicitly targets localhost or loopback
func TargetsLoopback(raw string) bool {
	return netguard.TargetsLoopback(raw)
}

// Reports whether webhook URL targets a private network host
func TargetsPrivate(raw string) bool {
	return netguard.TargetsPrivate(raw)
}

// Reports whether webhook URL targets a private or loopback host
func TargetsPrivateOrLoopback(raw string) bool {
	return netguard.TargetsPrivateOrLoopback(raw)
}
