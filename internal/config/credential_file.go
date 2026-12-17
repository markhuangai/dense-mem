package config

import (
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/markhuangai/dense-mem/internal/observability"
)

func (in inputs) loadCredentialFile(field, direct string) (string, error) {
	path := in.get(field + "_FILE")
	if path == "" {
		return direct, nil
	}
	fail := func(reason string) (string, error) {
		return "", &ValidationError{Field: field + "_FILE", Message: reason}
	}
	if direct != "" {
		return fail("choose one credential source: direct value or file")
	}
	// Nonblocking open prevents a secret path targeting a FIFO from hanging startup.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fail("mount a readable regular credential file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fail("mount a readable regular credential file")
	}
	content, err := io.ReadAll(io.LimitReader(file, observability.MaxCredentialSecretBytes+3))
	if err != nil {
		return fail("mount a readable regular credential file")
	}
	key := string(content)
	if strings.HasSuffix(key, "\n") {
		key = strings.TrimSuffix(strings.TrimSuffix(key, "\n"), "\r")
	}
	validHeaderValue := true
	for i := 0; i < len(key); i++ {
		if (key[i] < 0x20 && key[i] != '\t') || key[i] == 0x7f {
			validHeaderValue = false
			break
		}
	}
	if len(key) == 0 || len(key) > observability.MaxCredentialSecretBytes || strings.TrimSpace(key) != key || !validHeaderValue {
		return fail("provide one nonempty HTTP header credential line of at most 8192 bytes without surrounding whitespace")
	}
	return key, nil
}
