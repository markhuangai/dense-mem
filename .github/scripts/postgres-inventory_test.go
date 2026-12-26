package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPostgresInventory(t *testing.T) {
	const source = `//go:build integration

package sample_test

import tt "testing"

func TestSeedRestore(t *tt.T) {}
func TestSeedMeasurement(t *tt.T) {}
func TestAuditWrite(t *tt.T) {}
`
	for _, tc := range []struct {
		name, policy, extra, want, wantErr string
	}{
		{
			name: "ordinary policy file", policy: "ordinary.json",
			want: `[{"id":"./sample/TestSeedRestore","package":"./sample","name":"TestSeedRestore"}]`,
		},
		{
			name: "support policy on stdin", policy: "-",
			want: `[{"id":"./sample/TestAuditWrite","package":"./sample","name":"TestAuditWrite"}]`,
		},
		{
			name: "duplicate after a valid test", policy: "ordinary.json",
			extra:   "func TestSeedRestore(t *tt.T) {}",
			wantErr: "ambiguous or invalid Go test ./sample/TestSeedRestore",
		},
		{
			name: "invalid signature after a valid test", policy: "-",
			extra:   "func TestAuditInvalid(t *tt.B) {}",
			wantErr: "ambiguous or invalid Go test ./sample/TestAuditInvalid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			pkg := filepath.Join(base, "sample")
			require.NoError(t, os.Mkdir(pkg, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(pkg, "active_test.go"), []byte(source+tc.extra), 0600))
			const inactive = "//go:build !integration\n\npackage sample_test\nfunc TestSeedInactive() {}\n"
			require.NoError(t, os.WriteFile(filepath.Join(pkg, "inactive_test.go"), []byte(inactive), 0600))

			output, err := runInventory(t, base, tc.policy)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, output, "a rejected inventory must not publish partial results")
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(output))
		})
	}
}

func runInventory(t *testing.T, base, policy string) ([]byte, error) {
	t.Helper()
	const ordinary = `{"packages":["./sample"],"run":"^TestSeed","skip":"Measurement$"}`
	const support = `{"packages":["./sample"],"run":"^TestAudit","skip":"^$"}`
	require.NoError(t, os.WriteFile(filepath.Join(base, "ordinary.json"), []byte(ordinary), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(base, "support.json"), []byte(support), 0600))
	if policy != "-" {
		policy = filepath.Join(base, policy)
	}
	in, err := os.Open(filepath.Join(base, "support.json"))
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(filepath.Join(base, "inventory.json"))
	require.NoError(t, err)
	defer out.Close()

	args, stdin, stdout := os.Args, os.Stdin, os.Stdout
	defer func() { os.Args, os.Stdin, os.Stdout = args, stdin, stdout }()
	os.Args, os.Stdin, os.Stdout = []string{"postgres-inventory", policy, base}, in, out
	err = inventory()
	output, readErr := os.ReadFile(out.Name())
	require.NoError(t, readErr)
	return output, err
}
