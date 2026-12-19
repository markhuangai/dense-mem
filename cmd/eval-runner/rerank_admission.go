package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

var errOwnedRerankAdmission = errors.New("owned rerank settings handoff could not be verified")

type verifiedRerankAdmission struct {
	dir, profileSHA string
	verifiedDir     os.FileInfo
}

// This source comes from the protected local workspace and an inspect-proven
// bind mount, never a runner argument, public MCP request or HTTP body.
func bindRerankAdmission(m evalharness.Manifest, setting func(string) string, app runtimeContainer) (*verifiedRerankAdmission, error) {
	temp := setting("RUNNER_TEMP")
	base := filepath.Join(temp, "dense-mem-eval-"+m.RunID)
	if !filepath.IsAbs(temp) || m.OutputDir != filepath.Join(base, "public") {
		return nil, errOwnedRerankAdmission
	}
	expected := filepath.Join(base, rerankwire.SettingsMountName)
	profile := filepath.Join(base, "profile.json")
	count := 0
	for _, mount := range app.Mounts {
		if mount.Destination != rerankwire.SettingsMountPath {
			continue
		}
		if mount.Type != "bind" || mount.RW || mount.Source != expected {
			return nil, errOwnedRerankAdmission
		}
		count++
	}
	// No aliases or symlinks to another job's handoff. The server cannot
	// write it; no unrelated asset enters this mount.
	resolved, e := filepath.EvalSymlinks(expected)
	host, he := os.Lstat(expected)
	parent, pe := os.Lstat(base)
	pin, pine := os.Lstat(profile)
	if count != 1 || e != nil || resolved != expected || he != nil || !host.IsDir() || host.Mode().Perm() != 0755 ||
		pe != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 ||
		pine != nil || !pin.Mode().IsRegular() || pin.Mode().Perm() != 0444 {
		return nil, errOwnedRerankAdmission
	}
	var sha string
	for _, v := range app.Config.Env {
		if x, ok := strings.CutPrefix(v, "DENSE_MEM_EVAL_BINDING_SHA256="); ok {
			if sha != "" {
				return nil, errOwnedRerankAdmission
			}
			sha = x
		}
	}
	if sha == "" {
		return nil, errOwnedRerankAdmission
	}
	entries, err := os.ReadDir(expected)
	if err != nil || len(entries) != 0 {
		return nil, errOwnedRerankAdmission
	}
	return &verifiedRerankAdmission{dir: expected, profileSHA: sha, verifiedDir: host}, nil
}

func (a *verifiedRerankAdmission) publish(ctx context.Context, revision string) error {
	if a == nil || ctx.Err() != nil {
		return errOwnedRerankAdmission
	}
	r := rerankwire.SettingsReceipt{Version: rerankwire.SettingsReceiptVersion, ProfileSHA256: a.profileSHA, SettingsRevision: revision}
	if !r.ValidFor(a.profileSHA) {
		return errOwnedRerankAdmission
	}
	body, err := json.Marshal(r)
	if err != nil || len(body) > rerankwire.MaxSettingsReceiptBytes {
		return errOwnedRerankAdmission
	}
	root, err := os.OpenRoot(a.dir)
	if err != nil {
		return errOwnedRerankAdmission
	}
	defer root.Close()
	actual, statErr := root.Stat(".")
	if statErr != nil || a.verifiedDir == nil || !os.SameFile(a.verifiedDir, actual) || actual.Mode() != a.verifiedDir.Mode() {
		return errOwnedRerankAdmission
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil || len(entries) != 0 {
		return errOwnedRerankAdmission
	}
	const staging = ".settings-staging"
	f, err := root.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errOwnedRerankAdmission
	}
	defer root.Remove(staging)
	n, err := f.Write(body)
	if err == nil && n == len(body) {
		err = f.Chmod(0444)
	} else if err == nil {
		err = errOwnedRerankAdmission
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil || ctx.Err() != nil {
		return errOwnedRerankAdmission
	}
	// No replacing old state, including an interrupted or attempted
	// second invocation. A reader only sees a complete regular file.
	if err := root.Link(staging, rerankwire.SettingsReceiptName); err != nil {
		return errOwnedRerankAdmission
	}
	if err := root.Remove(staging); err != nil {
		return errOwnedRerankAdmission
	}
	dir, err := root.Open(".")
	if err != nil {
		return errOwnedRerankAdmission
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return errOwnedRerankAdmission
	}
	return nil
}
