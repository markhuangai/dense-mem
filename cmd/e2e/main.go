package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

type databaseCase struct {
	ID               string   `json:"id"`
	Package          string   `json:"package"`
	Run              string   `json:"run"`
	Phase            string   `json:"phase"`
	Scenario         string   `json:"scenario,omitempty"`
	Source           string   `json:"source"`
	RequiredSubtests []string `json:"required_subtests,omitempty"`
	Capability       string   `json:"-"`
	Profile          string   `json:"-"`
}

var subtestSuffix = regexp.MustCompile(`^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$`)

type caseFragment struct {
	Version    int            `json:"version"`
	Capability string         `json:"capability"`
	Cases      []databaseCase `json:"cases"`
}

type databaseCaseBaseline struct {
	ID       string `json:"id"`
	Run      string `json:"run"`
	Phase    string `json:"phase"`
	Scenario string `json:"scenario,omitempty"`
}

type databaseCaseBaselineFile struct {
	Version int                    `json:"version"`
	Cases   []databaseCaseBaseline `json:"cases"`
}

type goEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
}

func loadDatabaseCaseBaseline(root string) ([]databaseCaseBaseline, error) {
	path := filepath.Join(root, "cmd", "e2e", "testdata", "database-case-baseline.json")
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read database case baseline: %w", err)
	}
	var baseline databaseCaseBaselineFile
	if err := json.Unmarshal(contents, &baseline); err != nil {
		return nil, fmt.Errorf("decode database case baseline: %w", err)
	}
	if baseline.Version != 1 || len(baseline.Cases) == 0 {
		return nil, errors.New("database case baseline has invalid version or no cases")
	}
	seen := make(map[string]struct{}, len(baseline.Cases))
	for _, item := range baseline.Cases {
		if item.ID == "" || item.Run == "" || item.Phase == "" {
			return nil, fmt.Errorf("database case baseline has incomplete case %q", item.ID)
		}
		if _, exists := seen[item.ID]; exists {
			return nil, fmt.Errorf("database case baseline has duplicate case %s", item.ID)
		}
		seen[item.ID] = struct{}{}
	}
	return baseline.Cases, nil
}

func validateDatabaseCaseBaseline(baseline []databaseCaseBaseline, current []databaseCase) error {
	currentByID := make(map[string]databaseCase, len(current))
	for _, item := range current {
		if _, exists := currentByID[item.ID]; exists {
			return fmt.Errorf("database case registry has duplicate case %s", item.ID)
		}
		currentByID[item.ID] = item
	}
	for _, expected := range baseline {
		actual, exists := currentByID[expected.ID]
		if !exists {
			return fmt.Errorf("database case baseline case %s is missing", expected.ID)
		}
		if actual.Run != expected.Run || actual.Phase != expected.Phase || actual.Scenario != expected.Scenario {
			return fmt.Errorf("database case baseline case %s changed execution selection", expected.ID)
		}
	}
	return nil
}

var testDeclarationName = regexp.MustCompile("^Test($|[^\\p{Ll}])")

// Match the signatures accepted by go test. TestMain(*testing.M) is a harness.
func integrationRoot(fn *ast.FuncDecl) bool {
	if fn.Recv != nil || !testDeclarationName.MatchString(fn.Name.Name) ||
		fn.Type.TypeParams != nil || fn.Type.Results.NumFields() != 0 || fn.Type.Params.NumFields() != 1 {
		return false
	}
	ptr, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch name := ptr.X.(type) {
	case *ast.Ident:
		return name.Name == "T"
	case *ast.SelectorExpr:
		return name.Sel.Name == "T"
	}
	return false
}

func main() {
	rootFlag := flag.String("root", "", "repository root; defaults to the parent of this module")
	phaseFlag := flag.String("phase", "precheck", "case phase: precheck or scenario")
	capabilityFlag := flag.String("capability", "", "comma-separated capability names")
	scenarioFlag := flag.String("scenario", "", "scenario name for scenario-owned cases")
	caseFlag := flag.String("case", "", "comma-separated case IDs")
	listFlag := flag.Bool("list", false, "list selected case IDs and exit")
	listCapabilitiesFlag := flag.Bool("list-capabilities", false, "list populated capability fragments for the selected phase and scenario")
	timeoutFlag := flag.Duration("timeout", 20*time.Minute, "maximum duration for each package batch")
	totalTimeoutFlag := flag.Duration("total-timeout", 0, "maximum duration for the selected database phase; zero disables the phase-wide limit")
	flag.Parse()

	flag.Visit(func(f *flag.Flag) {
		if f.Name == "case" && *caseFlag == "" {
			fatal(fmt.Errorf("empty database case selection"))
		}
	})
	root, err := repositoryRoot(*rootFlag)
	if err != nil {
		fatal(err)
	}
	if *phaseFlag != "precheck" && *phaseFlag != "scenario" {
		fatal(fmt.Errorf("invalid phase %q", *phaseFlag))
	}
	if *timeoutFlag <= 0 {
		fatal(errors.New("timeout must be positive"))
	}
	if *totalTimeoutFlag < 0 {
		fatal(errors.New("total-timeout cannot be negative"))
	}

	cases, err := loadCases(root, *phaseFlag, *capabilityFlag, *scenarioFlag, *caseFlag)
	if err != nil {
		fatal(err)
	}
	if len(cases) == 0 && !*listCapabilitiesFlag {
		fatal(errors.New("no database cases selected"))
	}
	if *listCapabilitiesFlag {
		capabilities := make(map[string]bool)
		for _, item := range cases {
			capabilities[item.Capability] = true
		}
		values := make([]string, 0, len(capabilities))
		for capability := range capabilities {
			values = append(values, capability)
		}
		sort.Strings(values)
		for _, capability := range values {
			fmt.Println(capability)
		}
		return
	}
	if *listFlag {
		for _, item := range cases {
			fmt.Println(item.ID)
		}
		return
	}

	var deadline time.Time
	if *totalTimeoutFlag > 0 {
		deadline = time.Now().Add(*totalTimeoutFlag)
	}
	batches, err := plannedBatches(root, cases, os.Getenv("DENSE_MEM_PG_PROFILES"), os.Getenv("DENSE_MEM_PG_COVERPKG"))
	if err != nil {
		fatal(err)
	}
	for _, batch := range batches {
		batchTimeout := *timeoutFlag
		if batch.CoverageTimeout > 0 {
			batchTimeout = min(batchTimeout, batch.CoverageTimeout)
		}
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				fatal(fmt.Errorf("selected database phase exceeded %s", *totalTimeoutFlag))
			}
			if remaining < batchTimeout {
				batchTimeout = remaining
			}
		}
		if err := runBatch(root, batch, batchTimeout); err != nil {
			fatal(err)
		}
	}
}

func repositoryRoot(value string) (string, error) {
	if value != "" {
		return filepath.Abs(value)
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(workingDirectory, "..", ".."))
}

func loadCases(root, phase, capabilityValue, scenarioValue, caseValue string) ([]databaseCase, error) {
	registryDirectory := filepath.Join(root, "scripts", "e2e-db-cases")
	entries, err := os.ReadDir(registryDirectory)
	if err != nil {
		return nil, fmt.Errorf("read database case registry: %w", err)
	}

	capabilities := splitFilter(capabilityValue)
	caseIDs := make(map[string]bool)
	if caseValue != "" {
		for _, value := range strings.Split(caseValue, ",") {
			if value == "" || caseIDs[value] || strings.TrimSpace(value) != value {
				return nil, fmt.Errorf("invalid or duplicate database case selection")
			}
			caseIDs[value] = true
		}
	}
	seen := make(map[string]bool)
	allCases := make([]databaseCase, 0)
	selected := make([]databaseCase, 0)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		capability := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		capabilitySelected := len(capabilities) == 0 || contains(capabilities, capability)
		contents, err := os.ReadFile(filepath.Join(registryDirectory, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read database case registry %s: %w", entry.Name(), err)
		}
		var fragment caseFragment
		if err := json.Unmarshal(contents, &fragment); err != nil {
			return nil, fmt.Errorf("decode database case registry %s: %w", entry.Name(), err)
		}
		if fragment.Version != 1 || fragment.Capability != capability {
			return nil, fmt.Errorf("database case registry %s has invalid version or capability", entry.Name())
		}
		for _, item := range fragment.Cases {
			item.Capability = capability
			if item.ID == "" || item.Package == "" || item.Run == "" || !filepath.IsLocal(item.Source) {
				return nil, fmt.Errorf("database case %s has incomplete identity", item.ID)
			}
			if item.Phase != "precheck" && item.Phase != "scenario" {
				return nil, fmt.Errorf("database case %s has invalid phase %q", item.ID, item.Phase)
			}
			if item.Phase == "scenario" && item.Scenario == "" {
				return nil, fmt.Errorf("scenario case %s has no scenario owner", item.ID)
			}
			if _, err := regexp.Compile(item.Run); err != nil {
				return nil, fmt.Errorf("database case %s has invalid run expression: %w", item.ID, err)
			}
			if len(item.RequiredSubtests) > 128 {
				return nil, fmt.Errorf("too many required subtests for %s", item.ID)
			}
			checked := make(map[string]bool)
			for _, sub := range item.RequiredSubtests {
				if checked[sub] || len(sub) > 256 || !subtestSuffix.MatchString(sub) {
					return nil, fmt.Errorf("invalid or duplicate required subtest in %s", item.ID)
				}
				checked[sub] = true
			}
			if seen[item.ID] {
				return nil, fmt.Errorf("duplicate database case %s", item.ID)
			}
			seen[item.ID] = true
			allCases = append(allCases, item)
			if !capabilitySelected || item.Phase != phase || (scenarioValue != "" && item.Scenario != scenarioValue) || (len(caseIDs) > 0 && !caseIDs[item.ID]) {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(item.Source))); err != nil {
				return nil, fmt.Errorf("database case %s source %s is unavailable: %w", item.ID, item.Source, err)
			}
			selected = append(selected, item)
		}
	}
	if err := reconcileCaseRegistry(root, allCases); err != nil {
		return nil, err
	}
	if len(caseIDs) > 0 && len(selected) != len(caseIDs) {
		for id := range caseIDs {
			if !slices.ContainsFunc(selected, func(c databaseCase) bool { return c.ID == id }) {
				return nil, fmt.Errorf("database case %s missing from selected phase %s", id, phase)
			}
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Package == selected[j].Package {
			return selected[i].ID < selected[j].ID
		}
		return selected[i].Package < selected[j].Package
	})
	return selected, nil
}

func skipGeneratedEvaluationTree(root, path string) (bool, error) {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false, err
	}
	relative = filepath.ToSlash(relative)
	return relative == "tests/eval" || strings.HasPrefix(relative, "tests/eval/") ||
		relative == "tmp" || strings.HasPrefix(relative, "tmp/") ||
		relative == "temp" || strings.HasPrefix(relative, "temp/"), nil
}

func reconcileCaseRegistry(root string, cases []databaseCase) error {
	registered := make(map[string]databaseCase, len(cases))
	for _, item := range cases {
		name := testName(item.Run)
		if name == "" || !strings.HasPrefix(name, "Test") {
			return fmt.Errorf("database case %s has no concrete test name", item.ID)
		}
		key := item.Source + "\x00" + name
		if _, exists := registered[key]; exists {
			return fmt.Errorf("database case registry maps %s to multiple cases", key)
		}
		registered[key] = item
	}

	ordinary := build.Default
	tagged := ordinary
	tagged.BuildTags = []string{"integration"}
	declared := make(map[string]bool, len(registered))
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			skip, err := skipGeneratedEvaluationTree(root, path)
			if err != nil {
				return err
			}
			if skip {
				return filepath.SkipDir
			}
			switch entry.Name() {
			case ".git", "node_modules", ".cache":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		source := filepath.ToSlash(relative)
		withTag, err := tagged.MatchFile(filepath.Dir(path), entry.Name())
		if err != nil {
			return fmt.Errorf("read integration test source %s: %w", source, err)
		}
		withoutTag, err := ordinary.MatchFile(filepath.Dir(path), entry.Name())
		if err != nil {
			return err
		}
		if !withTag || withoutTag {
			if strings.HasSuffix(entry.Name(), "_integration_test.go") && withoutTag {
				return fmt.Errorf("integration test source %s must use the integration build tag", source)
			}
			return nil
		}
		packageName := "./" + filepath.ToSlash(filepath.Dir(relative))
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse integration test source: %w", err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || !integrationRoot(function) {
				continue
			}
			name := function.Name.Name
			key := source + "\x00" + name
			item, ok := registered[key]
			if !ok {
				return fmt.Errorf("database case registry has no entry for %s in %s", name, source)
			}
			if item.Package != packageName {
				return fmt.Errorf("database case %s uses package %s, want %s for %s", item.ID, item.Package, packageName, source)
			}
			if declared[key] {
				return fmt.Errorf("duplicate test declaration %s in %s", name, source)
			}
			declared[key] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	for key, item := range registered {
		if !declared[key] {
			return fmt.Errorf("database case %s has no declaration in %s", item.ID, item.Source)
		}
	}
	return nil
}

func splitFilter(value string) []string {
	items := make([]string, 0)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			items = append(items, item)
		}
	}
	return items
}

func contains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

type packageBatch struct {
	Package         string
	Cases           []databaseCase
	CoverageFile    string
	CoverPackages   string
	CoverageTimeout time.Duration
}

const maxDatabaseCasesPerBatch = 40

func groupCases(cases []databaseCase) []packageBatch {
	byPackage := make(map[string][]databaseCase)
	for _, item := range cases {
		k := item.Package + "|" + item.Profile
		byPackage[k] = append(byPackage[k], item)
	}
	packages := make([]string, 0, len(byPackage))
	for packageName := range byPackage {
		packages = append(packages, packageName)
	}
	sort.Strings(packages)
	batches := make([]packageBatch, 0, len(packages))
	for _, packageName := range packages {
		items := byPackage[packageName]
		sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		for start := 0; start < len(items); start += maxDatabaseCasesPerBatch {
			end := start + maxDatabaseCasesPerBatch
			if end > len(items) {
				end = len(items)
			}
			batches = append(batches, packageBatch{Package: items[start].Package, Cases: items[start:end]})
		}
	}
	return batches
}

// Instrument only the explicitly assigned intersection of prechecks and coverage.
// A profile belongs to a single package batch. Timed cases retain the plain driver.
func plannedBatches(root string, cases []databaseCase, raw, coverpkg string) ([]packageBatch, error) {
	if raw == "" {
		return groupCases(cases), nil
	}
	profiles := map[string]struct{ Group, Timeout string }{}
	if err := json.Unmarshal([]byte(raw), &profiles); err != nil || len(profiles) == 0 || coverpkg == "" {
		return nil, errors.New("invalid PostgreSQL profile assignment")
	}
	command := exec.Command("bash", "scripts/go-packages.sh", "--coverage")
	command.Dir = root
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("discover container coverage packages: %w", err)
	}
	var names []string
	for _, name := range strings.Fields(string(output)) {
		if !strings.HasSuffix(name, "/cmd/server") {
			names = append(names, name)
		}
	}
	if strings.Join(names, ",") != coverpkg {
		return nil, errors.New("container coverage packages differ from checkout")
	}
	if err := os.Mkdir(filepath.Join(root, "postgres-profiles"), 0700); err != nil {
		return nil, err
	}
	timeouts := map[string]time.Duration{}
	matched := 0
	for i, c := range cases {
		pr, ok := profiles[c.ID]
		if !ok {
			continue
		}
		duration, err := time.ParseDuration(pr.Timeout)
		if err != nil || duration <= 0 || !regexp.MustCompile("^[a-z_]+$").MatchString(pr.Group) || c.Phase != "precheck" || (timeouts[pr.Group] != 0 && timeouts[pr.Group] != duration) {
			return nil, errors.New("invalid coverage group or timeout")
		}
		cases[i].Profile = pr.Group
		timeouts[pr.Group] = duration
		matched++
	}
	if matched != len(profiles) {
		return nil, errors.New("coverage requested an unselected case")
	}
	batches := groupCases(cases)
	sequence := map[string]int{}
	for i, b := range batches {
		if name := b.Cases[0].Profile; name != "" {
			batches[i].CoverageFile = filepath.Join("postgres-profiles", fmt.Sprintf("%s-%d.raw", name, sequence[name]))
			sequence[name]++
			batches[i].CoverPackages = coverpkg
			batches[i].CoverageTimeout = timeouts[name]
		}
	}
	return batches, nil
}

func runBatch(root string, batch packageBatch, timeout time.Duration) (resultErr error) {
	started := time.Now()
	reportBatch(batch, timeout, started, "started")
	defer func() {
		outcome := "passed"
		if resultErr != nil {
			outcome = "failed"
		}
		reportBatch(batch, timeout, started, outcome)
	}()
	parts := make([]string, 0, len(batch.Cases))
	for _, item := range batch.Cases {
		parts = append(parts, "(?:"+item.Run+")")
	}
	pattern := "^(?:" + strings.Join(parts, "|") + ")$"
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	testTimeout := timeout
	if timeout > time.Minute {
		testTimeout -= min(time.Minute, timeout/100)
	}
	args := []string{"test", "-tags=integration", "-json", "-count=1", "-timeout", testTimeout.String(), "-run", pattern}
	if batch.CoverageFile != "" {
		args = append(args, "-covermode=atomic", "-coverpkg="+batch.CoverPackages, "-coverprofile="+batch.CoverageFile)
	}
	command := exec.CommandContext(ctx, "go", append(args, batch.Package)...)
	command.Dir = root
	command.Env = append(os.Environ(), "DENSE_MEM_E2E_DB_RUNNER=1")
	var output strings.Builder
	command.Stdout = io.MultiWriter(os.Stdout, &output)
	command.Stderr = io.MultiWriter(os.Stderr, &output)
	fmt.Printf("running %d database cases in %s\n", len(batch.Cases), batch.Package)
	err := command.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("database batch %s exceeded %s: %w", batch.Package, timeout, ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("database batch %s failed: %w", batch.Package, err)
	}
	result := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(output.String()))
	for scanner.Scan() {
		var event goEvent
		if json.Unmarshal([]byte(scanner.Text()), &event) != nil || event.Test == "" {
			continue
		}
		if event.Action == "pass" || event.Action == "skip" || event.Action == "fail" {
			if _, exists := result[event.Test]; exists {
				return fmt.Errorf("database case %s executed more than once", event.Test)
			}
			result[event.Test] = event.Action
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read database batch %s output: %w", batch.Package, err)
	}
	expected := make(map[string]bool)
	for _, item := range batch.Cases {
		name := testName(item.Run)
		expected[name] = true
		action, ok := result[name]
		if !ok {
			return fmt.Errorf("required database case %s did not execute", item.ID)
		}
		if action != "pass" {
			return fmt.Errorf("required database case %s ended with %s", item.ID, action)
		}
		for sub, action := range result {
			if strings.HasPrefix(sub, name+"/") && action != "pass" {
				return fmt.Errorf("database subtest %s ended with %s", sub, action)
			}
		}
		for _, suffix := range item.RequiredSubtests {
			sub := name + "/" + suffix
			if outcome := result[sub]; outcome != "pass" {
				return fmt.Errorf("required database subtest %s did not pass: %s", sub, outcome)
			}
		}
	}
	for name := range result {
		parent, _, _ := strings.Cut(name, "/")
		if !expected[parent] {
			return fmt.Errorf("unexpected database case %s", name)
		}
	}
	return nil
}

func reportBatch(batch packageBatch, budget time.Duration, started time.Time, outcome string) {
	ids := make([]string, 0, len(batch.Cases))
	for _, item := range batch.Cases {
		ids = append(ids, item.ID)
	}
	level := "INFO"
	if outcome == "failed" {
		level = "ERROR"
	}
	_ = json.NewEncoder(os.Stderr).Encode(map[string]any{
		"event": "database_batch_progress", "level": level, "time": time.Now().UTC().Format(time.RFC3339Nano),
		"run_id": os.Getenv("DENSE_MEM_CI_PRECHECK_RUN_ID"), "run_attempt": os.Getenv("DENSE_MEM_CI_PRECHECK_RUN_ATTEMPT"),
		"scenario": os.Getenv("DENSE_MEM_E2E_SCENARIO"), "package": batch.Package,
		"source_revision": os.Getenv("DENSE_MEM_E2E_COMMIT_SHA"), "image_digest": os.Getenv("DENSE_MEM_CI_PRECHECK_IMAGE_DIGEST"),
		"profile": strings.TrimPrefix(batch.CoverageFile, "postgres-profiles/"), "cases": ids, "selected_count": len(ids), "outcome": outcome,
		"elapsed_ms": time.Since(started).Milliseconds(), "budget_ms": budget.Milliseconds(),
		"remaining_ms": max(0, (budget - time.Since(started)).Milliseconds()),
	})
}

func testName(expression string) string {
	expression = strings.TrimPrefix(expression, "^")
	expression = strings.TrimSuffix(expression, "$")
	if index := strings.IndexAny(expression, "(|"); index >= 0 {
		expression = expression[:index]
	}
	return expression
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "dense-mem E2E database runner: %v\n", err)
	os.Exit(1)
}
