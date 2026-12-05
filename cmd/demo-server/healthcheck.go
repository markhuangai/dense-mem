package main

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/markhuangai/dense-mem/cmd/internal/serverapp"
)

func healthcheckURL(address string) (string, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return "", errors.New("healthcheck requires a numeric listener port")
	}
	for _, digit := range port {
		if digit < '0' || digit > '9' {
			return "", errors.New("healthcheck requires a numeric listener port")
		}
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return "", errors.New("healthcheck requires a listener port between 1 and 65535")
	}
	return "http://" + net.JoinHostPort("127.0.0.1", strconv.FormatUint(number, 10)) + "/health", nil
}

func checkHealth() error {
	url, err := healthcheckURL(serverapp.PublicHTTPAddress())
	if err != nil {
		return err
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Get(url)
	if err != nil {
		return errors.New("healthcheck request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("healthcheck returned an unsuccessful status")
	}
	return nil
}
