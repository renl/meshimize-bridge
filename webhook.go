package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const webhookSecretPrefix = "whsec_"

func newWebhookSecret() string {
	key := make([]byte, 32)
	rand.Read(key)
	return webhookSecretPrefix + base64.StdEncoding.EncodeToString(key)
}

// checkWebhookURL refuses what can never be a local webhook. The address itself
// is checked again on each attempt.
func checkWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https":
		return errors.New("enter a full address, such as http://127.0.0.1:8644/webhooks/meshimize")
	case u.User != nil:
		return errors.New("the address can't contain a name or password")
	case u.Fragment != "":
		return errors.New("the address can't contain #")
	}
	return nil
}

var errNotLocal = errors.New("the webhook's address isn't on this computer or a private network")

func localAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate()
}

// webhookClient connects only to addresses that it has just checked.
func webhookClient(lookup func(context.Context, string) ([]netip.Addr, error)) *http.Client {
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addresses) == 0 {
			return nil, errors.New("the webhook's name has no address")
		}
		// One public answer is enough to refuse the name.
		for _, ip := range addresses {
			if !localAddress(ip) {
				return nil, errNotLocal
			}
		}
		var conn net.Conn
		for _, ip := range addresses {
			dialer := net.Dialer{Timeout: 5 * time.Second}
			conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dial,
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 5 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func signWebhook(secret, id, timestamp string, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, webhookSecretPrefix))
	if err != nil {
		return "", errors.New("the webhook secret is damaged")
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%s.%s", id, timestamp, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// callWebhook makes one attempt.
func callWebhook(ctx context.Context, client *http.Client, address, secret string, hint Hint) error {
	body, id := hint.JSON(), hint.LastID()
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature, err := signWebhook(secret, id, timestamp, body)
	if err != nil {
		return stopError{err}
	}
	sent := false
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// Part of the request may have arrived once Bridge starts to write it.
		WroteHeaderField: func(string, []string) { sent = true },
	})
	req, err := http.NewRequestWithContext(ctx, "POST", address, bytes.NewReader(body))
	if err != nil {
		return stopError{errors.New("the webhook's address isn't valid")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "meshimize-bridge/"+version)
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", timestamp)
	req.Header.Set("webhook-signature", signature)

	res, err := client.Do(req)
	switch {
	case errors.Is(err, errNotLocal):
		return errNotLocal
	case err != nil && sent:
		return errUnclear
	case err != nil:
		return errors.New("the webhook didn't answer")
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch code := res.StatusCode; {
	case code/100 == 2:
		return nil
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		return fmt.Errorf("the webhook answered %d", code)
	case code/100 == 5:
		return errUnclear
	default:
		return stopError{fmt.Errorf("the webhook answered %d", code)}
	}
}

// stopError needs the owner. Trying again wouldn't help.
type stopError struct{ error }
