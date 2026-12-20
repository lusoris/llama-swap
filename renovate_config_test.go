package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The hand-written config is small, so cap every package rule scan.
const maxRenovatePackageRules = 64

// maxHoldRuleKeys bounds the raw-key scan of a hold rule; a valid hold has
// at most six keys.
const maxHoldRuleKeys = 16

type renovateConfig struct {
	CustomManagers []renovateCustomManager `json:"customManagers"`
	PackageRules   []renovatePackageRule   `json:"packageRules"`
}

type renovateCustomManager struct {
	CustomType          string   `json:"customType"`
	Description         string   `json:"description"`
	ManagerFilePatterns []string `json:"managerFilePatterns"`
	MatchStrings        []string `json:"matchStrings"`
	DatasourceTemplate  string   `json:"datasourceTemplate"`
	VersioningTemplate  string   `json:"versioningTemplate"`
}

type renovatePackageRule struct {
	Description       string            `json:"description"`
	MatchFileNames    []string          `json:"matchFileNames"`
	MatchPackageNames []string          `json:"matchPackageNames"`
	MatchDepNames     []string          `json:"matchDepNames"`
	MatchDepTypes     []string          `json:"matchDepTypes"`
	RangeStrategy     string            `json:"rangeStrategy"`
	MatchUpdateTypes  []string          `json:"matchUpdateTypes"`
	MatchManagers     []string          `json:"matchManagers"`
	Constraints       map[string]string `json:"constraints"`
	AllowedVersions   string            `json:"allowedVersions"`
	Enabled           *bool             `json:"enabled"`
	raw               map[string]json.RawMessage
}

// Preserve keys that the typed rule does not model, including future selectors.
func (rule *renovatePackageRule) UnmarshalJSON(data []byte) error {
	type plainRule renovatePackageRule
	var decoded plainRule
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("decode Renovate package rule: %w", err)
	}
	if err := json.Unmarshal(data, &decoded.raw); err != nil {
		return fmt.Errorf("decode Renovate package rule keys: %w", err)
	}
	*rule = renovatePackageRule(decoded)
	return nil
}

func checkRenovateRuleCount(rules []renovatePackageRule) error {
	if len(rules) > maxRenovatePackageRules {
		return fmt.Errorf("found %d Renovate package rules, maximum is %d", len(rules), maxRenovatePackageRules)
	}
	return nil
}

func loadRenovateConfig(t *testing.T, path string) renovateConfig {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	var cfg renovateConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("failed to parse %s: %v", path, err)
	}
	return cfg
}

func findCUDAManager(t *testing.T, cfg renovateConfig) renovateCustomManager {
	t.Helper()
	targetPattern := `/^docker/unified/build-image\.sh$/`
	for _, mgr := range cfg.CustomManagers {
		if slices.Contains(mgr.ManagerFilePatterns, targetPattern) {
			return mgr
		}
	}
	t.Fatalf("customManager with managerFilePatterns containing %q not found in renovate.json", targetPattern)
	return renovateCustomManager{}
}

func findCUDAPackageRule(t *testing.T, cfg renovateConfig) (renovatePackageRule, int) {
	t.Helper()
	if err := checkRenovateRuleCount(cfg.PackageRules); err != nil {
		t.Fatal(err)
	}
	for idx, rule := range cfg.PackageRules {
		if slices.Contains(rule.MatchFileNames, "docker/unified/build-image.sh") &&
			slices.Contains(rule.MatchDepNames, "nvidia/cuda") {
			return rule, idx
		}
	}
	t.Fatalf("packageRule matching file 'docker/unified/build-image.sh' and dep 'nvidia/cuda' not found in renovate.json")
	return renovatePackageRule{}, -1
}

func readBuildImageScript(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	return string(data)
}

func checkCUDAManagerTemplates(t *testing.T, mgr renovateCustomManager) {
	t.Helper()
	if mgr.CustomType != "regex" {
		t.Errorf("customType = %q; want %q", mgr.CustomType, "regex")
	}
	if mgr.DatasourceTemplate != "docker" {
		t.Errorf("datasourceTemplate = %q; want %q", mgr.DatasourceTemplate, "docker")
	}
	if mgr.VersioningTemplate != "docker" {
		t.Errorf("versioningTemplate = %q; want %q", mgr.VersioningTemplate, "docker")
	}
	if len(mgr.MatchStrings) != 1 {
		t.Fatalf("matchStrings length = %d; want 1", len(mgr.MatchStrings))
	}
}

func compileCUDAManagerRegex(t *testing.T, mgr renovateCustomManager) *regexp.Regexp {
	t.Helper()
	mgrRegex, err := regexp.Compile(mgr.MatchStrings[0])
	if err != nil {
		t.Fatalf("failed to compile matchString %q: %v", mgr.MatchStrings[0], err)
	}
	return mgrRegex
}

func collectCUDAMatches(t *testing.T, script string, mgrRegex *regexp.Regexp) ([]string, []string, [][]string) {
	t.Helper()
	broadRe := regexp.MustCompile(`nvidia/cuda:[^"}\s]*@sha256:[a-f0-9]{64}`)

	var pinnedLiterals []string
	var managerMatches []string
	var managerSubmatches [][]string

	lines := strings.Split(script, "\n")
	for _, line := range lines {
		if strings.Contains(line, "<digest>") {
			continue
		}
		pinnedLiterals = append(pinnedLiterals, broadRe.FindAllString(line, -1)...)
		sub := mgrRegex.FindAllStringSubmatch(line, -1)
		for _, sm := range sub {
			managerMatches = append(managerMatches, sm[0])
			managerSubmatches = append(managerSubmatches, sm)
		}
	}

	if len(pinnedLiterals) < 1 {
		t.Fatalf("pinned literal count = %d; want at least 1", len(pinnedLiterals))
	}
	return pinnedLiterals, managerMatches, managerSubmatches
}

func comparePinnedLiterals(t *testing.T, pinned, matches []string) {
	t.Helper()
	if len(matches) != len(pinned) {
		t.Errorf("manager matched %d entries, want %d pinned literals", len(matches), len(pinned))
	}

	for i := 0; i < len(pinned); i++ {
		if i >= len(matches) {
			t.Errorf("pinned literal %d %q not matched by manager regex", i, pinned[i])
			continue
		}
		if matches[i] != pinned[i] {
			t.Errorf("match %d mismatch: got %q, want %q", i, matches[i], pinned[i])
		}
	}
	if len(matches) > len(pinned) {
		for i := len(pinned); i < len(matches); i++ {
			t.Errorf("unexpected manager match %d: %q", i, matches[i])
		}
	}
}

func getCaptureIndices(t *testing.T, mgrRegex *regexp.Regexp) (int, int, int) {
	t.Helper()
	depNameIdx := mgrRegex.SubexpIndex("depName")
	currentValueIdx := mgrRegex.SubexpIndex("currentValue")
	currentDigestIdx := mgrRegex.SubexpIndex("currentDigest")

	if depNameIdx == -1 {
		t.Fatalf("capture group 'depName' not found in manager matchString")
	}
	if currentValueIdx == -1 {
		t.Fatalf("capture group 'currentValue' not found in manager matchString")
	}
	if currentDigestIdx == -1 {
		t.Fatalf("capture group 'currentDigest' not found in manager matchString")
	}
	return depNameIdx, currentValueIdx, currentDigestIdx
}

func checkCUDACaptures(t *testing.T, mgrRegex *regexp.Regexp, submatches [][]string) {
	t.Helper()
	depNameIdx, currentValueIdx, currentDigestIdx := getCaptureIndices(t, mgrRegex)

	for i, sm := range submatches {
		depName := sm[depNameIdx]
		currentValue := sm[currentValueIdx]
		currentDigest := sm[currentDigestIdx]

		if depName != "nvidia/cuda" {
			t.Errorf("match %d: depName = %q; want %q", i, depName, "nvidia/cuda")
		}
		if currentValue == "" {
			t.Errorf("match %d: currentValue is empty", i)
		}
		if !strings.HasPrefix(currentDigest, "sha256:") || len(currentDigest) != 71 {
			t.Errorf("match %d: currentDigest = %q; want prefix 'sha256:' and length 71 (got length %d)",
				i, currentDigest, len(currentDigest))
		}
	}
}

func TestRenovateCUDAManagerMatchesDigestTable(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	mgr := findCUDAManager(t, cfg)
	checkCUDAManagerTemplates(t, mgr)

	mgrRegex := compileCUDAManagerRegex(t, mgr)
	buildScript := readBuildImageScript(t, "docker/unified/build-image.sh")
	pinnedLiterals, managerMatches, managerSubmatches := collectCUDAMatches(t, buildScript, mgrRegex)

	comparePinnedLiterals(t, pinnedLiterals, managerMatches)
	checkCUDACaptures(t, mgrRegex, managerSubmatches)
}

func checkRuleDisabled(t *testing.T, ruleIdx int, enabled *bool) {
	t.Helper()
	if enabled == nil {
		t.Errorf("packageRule[%d] enabled field is nil; want enabled == false", ruleIdx)
	} else if *enabled {
		t.Errorf("packageRule[%d] enabled = %t; want false", ruleIdx, *enabled)
	}
}

func checkUpdateTypesExact(t *testing.T, ruleIdx int, matchUpdateTypes []string) {
	t.Helper()
	expectedSet := map[string]bool{
		"major": true,
		"minor": true,
		"patch": true,
	}
	seenTypes := make(map[string]int)
	for _, ut := range matchUpdateTypes {
		seenTypes[ut]++
		if !expectedSet[ut] {
			t.Errorf("packageRule[%d] unexpected matchUpdateType %q (only major, minor, patch allowed)", ruleIdx, ut)
		}
	}
	for exp := range expectedSet {
		if seenTypes[exp] == 0 {
			t.Errorf("packageRule[%d] missing required matchUpdateType %q", ruleIdx, exp)
		}
	}
	if len(matchUpdateTypes) != len(expectedSet) {
		t.Errorf("packageRule[%d] matchUpdateTypes length = %d; want %d (%v)",
			ruleIdx, len(matchUpdateTypes), len(expectedSet), matchUpdateTypes)
	}
	if seenTypes["digest"] > 0 || seenTypes["pinDigest"] > 0 {
		t.Errorf("packageRule[%d] matchUpdateTypes must not contain 'digest' or 'pinDigest'", ruleIdx)
	}
}

func checkNoOtherRuleDisablesDigest(t *testing.T, cfg renovateConfig, ruleIdx int) {
	t.Helper()
	if err := checkRenovateRuleCount(cfg.PackageRules); err != nil {
		t.Fatal(err)
	}
	for i, otherRule := range cfg.PackageRules {
		if i == ruleIdx {
			continue
		}
		if file := digestDisabledCUDAFile(otherRule); file != "" {
			t.Errorf("other packageRule[%d] (%q) matches %s and disables digest updates", i, otherRule.Description, file)
		}
	}
}

func digestDisabledCUDAFile(rule renovatePackageRule) string {
	if rule.Enabled == nil || *rule.Enabled ||
		(len(rule.MatchUpdateTypes) != 0 && !slices.Contains(rule.MatchUpdateTypes, "digest") &&
			!slices.Contains(rule.MatchUpdateTypes, "pinDigest")) ||
		!renovateSelectorMatches(rule.MatchDepNames, "nvidia/cuda") ||
		!renovateSelectorMatches(rule.MatchPackageNames, "nvidia/cuda") {
		return ""
	}
	for _, file := range cudaHoldFiles {
		if renovateSelectorMatches(rule.MatchFileNames, file) {
			return file
		}
	}
	return ""
}

func renovateSelectorMatches(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	hasPositive, matchedPositive := false, false
	for _, pattern := range patterns {
		if rest, negative := strings.CutPrefix(pattern, "!"); negative {
			if renovatePatternMatches(rest, value) {
				return false
			}
			continue
		}
		hasPositive = true
		matchedPositive = matchedPositive || renovatePatternMatches(pattern, value)
	}
	return !hasPositive || matchedPositive
}

func renovatePatternMatches(pattern, value string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "/") {
		body, ignoreCase := strings.CutSuffix(pattern, "/i")
		if ignoreCase || strings.HasSuffix(pattern, "/") {
			if !ignoreCase {
				body = strings.TrimSuffix(pattern, "/")
			}
			body = strings.TrimPrefix(body, "/")
			if ignoreCase {
				body = "(?i)" + body
			}
			re, err := regexp.Compile(body)
			return err != nil || re.MatchString(value)
		}
	}
	// Unmodeled minimatch syntax must not make this guard miss a disabling rule.
	if strings.ContainsAny(pattern, `[]\`) {
		return true
	}
	re, err := regexp.Compile("(?i)^" + renovateGlobRegex(pattern) + "$")
	return err != nil || re.MatchString(value)
}

func appendRenovateGlobStar(result *strings.Builder, pattern string, i int) int {
	if i+1 == len(pattern) || pattern[i+1] != '*' {
		result.WriteString("[^/]*")
		return i
	}
	i++
	if i+1 < len(pattern) && pattern[i+1] == '/' {
		result.WriteString("(?:.*/)?")
		return i + 1
	}
	result.WriteString(".*")
	return i
}

func renovateGlobRegex(pattern string) string {
	var result strings.Builder
	braceDepth := 0
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			i = appendRenovateGlobStar(&result, pattern, i)
		case '?':
			result.WriteString("[^/]")
		case '{':
			braceDepth++
			result.WriteString("(?:")
		case '}':
			braceDepth--
			result.WriteByte(')')
		case ',':
			if braceDepth > 0 {
				result.WriteByte('|')
			} else {
				result.WriteByte(',')
			}
		default:
			result.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	return result.String()
}

func TestRenovate_DisabledDigestRuleSelectors(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule renovatePackageRule
		want bool
	}{
		{"no_update_types", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/build-image.sh"}}, true},
		{"file_glob", renovatePackageRule{Enabled: new(false), MatchUpdateTypes: []string{"digest"}, MatchFileNames: []string{"docker/unified/**"}}, true},
		{"file_regex", renovatePackageRule{Enabled: new(false), MatchUpdateTypes: []string{"pinDigest"}, MatchFileNames: []string{`/^docker\/unified\//`}}, true},
		{"no_files", renovatePackageRule{Enabled: new(false), MatchDepNames: []string{"nvidia/cuda"}}, true},
		{"file_star", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/build-*.sh"}}, true},
		{"file_question", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/build-image.s?"}}, true},
		{"file_brace", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/{base-cuda,runtime}.Dockerfile"}}, true},
		{"dependency_glob", renovatePackageRule{Enabled: new(false), MatchDepNames: []string{"nvidia/*"}}, true},
		{"package_regex", renovatePackageRule{Enabled: new(false), MatchPackageNames: []string{`/^nvidia\/cuda$/i`}}, true},
		{"praetor_engine", renovatePackageRule{Enabled: new(false), MatchPackageNames: []string{"cordanaLLM/praetor/**"}}, false},
		{"devcontainer", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{".devcontainer/devcontainer.json"}}, false},
		{"other_dependency", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/build-image.sh"}, MatchDepNames: []string{"alpine"}}, false},
		{"major_only", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/build-image.sh"}, MatchUpdateTypes: []string{"major"}}, false},
		{"negative_file", renovatePackageRule{Enabled: new(false), MatchFileNames: []string{"docker/unified/**", "!docker/unified/**"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := digestDisabledCUDAFile(tc.rule) != ""
			if got != tc.want {
				t.Errorf("digestDisabledCUDAFile() flagged = %t; want %t", got, tc.want)
			}
		})
	}
}

var cudaHoldFiles = []string{
	"docker/unified/build-image.sh",
	"docker/unified/base-cuda.Dockerfile",
	"docker/unified/runtime.Dockerfile",
}

func checkCUDAHoldFiles(rule renovatePackageRule) error {
	if len(rule.MatchFileNames) != len(cudaHoldFiles) {
		return fmt.Errorf("CUDA hold matches %d files, want %d: %v", len(rule.MatchFileNames), len(cudaHoldFiles), rule.MatchFileNames)
	}
	for _, file := range cudaHoldFiles {
		if !slices.Contains(rule.MatchFileNames, file) {
			return fmt.Errorf("CUDA hold missing %s", file)
		}
	}
	return nil
}

func TestRenovate_CUDAHoldCoversDefaults(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	rule, ruleIdx := findCUDAPackageRule(t, cfg)

	t.Run("AllFiles", func(t *testing.T) {
		if err := checkCUDAHoldFiles(rule); err != nil {
			t.Fatal(err)
		}
		if err := checkReviewedDisablingRules(cfg.PackageRules); err != nil {
			t.Fatal(err)
		}
	})

	for _, missing := range cudaHoldFiles[1:] {
		t.Run("Missing_"+missing, func(t *testing.T) {
			withoutFile := rule
			withoutFile.MatchFileNames = slices.DeleteFunc(slices.Clone(rule.MatchFileNames), func(file string) bool {
				return file == missing
			})
			if err := checkCUDAHoldFiles(withoutFile); err == nil {
				t.Fatalf("CUDA hold missing %s passed", missing)
			}
		})
	}

	t.Run("DigestAllowed", func(t *testing.T) {
		checkUpdateTypesExact(t, ruleIdx, rule.MatchUpdateTypes)
		checkNoOtherRuleDisablesDigest(t, cfg, ruleIdx)
	})
}

func TestRenovateCUDAPolicyDigestOnly(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	rule, ruleIdx := findCUDAPackageRule(t, cfg)

	checkRuleDisabled(t, ruleIdx, rule.Enabled)
	checkUpdateTypesExact(t, ruleIdx, rule.MatchUpdateTypes)
	checkNoOtherRuleDisablesDigest(t, cfg, ruleIdx)
}

type unifiedCUDADefaults struct {
	Version      string
	DevelImage   string
	RuntimeImage string
}

func parseScriptDefaultCUDAVersion(script string) (string, error) {
	re := regexp.MustCompile(`(?m)^\s*\*\)\s*[\r\n]+\s*CUDA_VERSION="\$\{CUDA_VERSION:-([^"}]+)\}"`)
	sub := re.FindStringSubmatch(script)
	if len(sub) < 2 {
		return "", fmt.Errorf("default CUDA_VERSION in *) branch not found in script")
	}
	return sub[1], nil
}

func parseScriptCUDAImageRefs(script string, version string) (string, string, error) {
	blockRe, err := regexp.Compile(`(?ms)^\s*` + regexp.QuoteMeta(version) + `\)\s*$(.*?);;`)
	if err != nil {
		return "", "", fmt.Errorf("compile version case regex: %w", err)
	}
	blockSub := blockRe.FindStringSubmatch(script)
	if len(blockSub) < 2 {
		return "", "", fmt.Errorf("case entry for CUDA_VERSION %q not found in script", version)
	}
	block := blockSub[1]

	develRe := regexp.MustCompile(`CUDA_DEVEL_IMAGE="\$\{CUDA_DEVEL_IMAGE:-([^"}]+)\}"`)
	develSub := develRe.FindStringSubmatch(block)
	if len(develSub) < 2 {
		return "", "", fmt.Errorf("CUDA_DEVEL_IMAGE for %q not found in script", version)
	}

	runtimeRe := regexp.MustCompile(`CUDA_RUNTIME_IMAGE="\$\{CUDA_RUNTIME_IMAGE:-([^"}]+)\}"`)
	runtimeSub := runtimeRe.FindStringSubmatch(block)
	if len(runtimeSub) < 2 {
		return "", "", fmt.Errorf("CUDA_RUNTIME_IMAGE for %q not found in script", version)
	}

	return develSub[1], runtimeSub[1], nil
}

func parseBuildScriptCUDADefaults(script string) (unifiedCUDADefaults, error) {
	version, err := parseScriptDefaultCUDAVersion(script)
	if err != nil {
		return unifiedCUDADefaults{}, err
	}
	devel, runtime, err := parseScriptCUDAImageRefs(script, version)
	if err != nil {
		return unifiedCUDADefaults{}, err
	}
	return unifiedCUDADefaults{
		Version:      version,
		DevelImage:   devel,
		RuntimeImage: runtime,
	}, nil
}

func parseDockerfileArg(content string, argName string) (string, error) {
	re, err := regexp.Compile(`(?m)^\s*ARG\s+` + regexp.QuoteMeta(argName) + `=([^\s]+)`)
	if err != nil {
		return "", err
	}
	sub := re.FindStringSubmatch(content)
	if len(sub) < 2 {
		return "", fmt.Errorf("ARG %s default not found in Dockerfile", argName)
	}
	return sub[1], nil
}

func verifyUnifiedCUDADefaults(scriptContent, baseDockerfile, runtimeDockerfile string) error {
	defaults, err := parseBuildScriptCUDADefaults(scriptContent)
	if err != nil {
		return fmt.Errorf("parse build-image.sh: %w", err)
	}

	baseDevel, err := parseDockerfileArg(baseDockerfile, "CUDA_DEVEL_IMAGE")
	if err != nil {
		return fmt.Errorf("parse base-cuda.Dockerfile: %w", err)
	}
	if baseDevel != defaults.DevelImage {
		return fmt.Errorf("base-cuda.Dockerfile CUDA_DEVEL_IMAGE = %q; want %q", baseDevel, defaults.DevelImage)
	}

	runtimeVer, err := parseDockerfileArg(runtimeDockerfile, "CUDA_VERSION")
	if err != nil {
		return fmt.Errorf("parse runtime.Dockerfile: %w", err)
	}
	if runtimeVer != defaults.Version {
		return fmt.Errorf("runtime.Dockerfile CUDA_VERSION = %q; want %q", runtimeVer, defaults.Version)
	}

	runtimeImg, err := parseDockerfileArg(runtimeDockerfile, "CUDA_RUNTIME_IMAGE")
	if err != nil {
		return fmt.Errorf("parse runtime.Dockerfile: %w", err)
	}
	if runtimeImg != defaults.RuntimeImage {
		return fmt.Errorf("runtime.Dockerfile CUDA_RUNTIME_IMAGE = %q; want %q", runtimeImg, defaults.RuntimeImage)
	}

	return nil
}

func runCUDADefaultsNegativeCases(t *testing.T, scriptContent, baseContent, runtimeContent string, defaults unifiedCUDADefaults) {
	t.Helper()
	cases := []struct {
		name        string
		script      string
		base        string
		runtime     string
		errContains string
	}{
		{
			name:        "stale_runtime_version",
			script:      scriptContent,
			base:        baseContent,
			runtime:     strings.Replace(runtimeContent, "ARG CUDA_VERSION="+defaults.Version, "ARG CUDA_VERSION=12.9.0", 1),
			errContains: "runtime.Dockerfile CUDA_VERSION",
		},
		{
			name:        "stale_devel_image",
			script:      scriptContent,
			base:        strings.Replace(baseContent, "ARG CUDA_DEVEL_IMAGE="+defaults.DevelImage, "ARG CUDA_DEVEL_IMAGE=nvidia/cuda:stale-devel@sha256:0000", 1),
			runtime:     runtimeContent,
			errContains: "base-cuda.Dockerfile CUDA_DEVEL_IMAGE",
		},
		{
			name:        "stale_runtime_image",
			script:      scriptContent,
			base:        baseContent,
			runtime:     strings.Replace(runtimeContent, "ARG CUDA_RUNTIME_IMAGE="+defaults.RuntimeImage, "ARG CUDA_RUNTIME_IMAGE=nvidia/cuda:stale-runtime@sha256:0000", 1),
			errContains: "runtime.Dockerfile CUDA_RUNTIME_IMAGE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkErr := verifyUnifiedCUDADefaults(tc.script, tc.base, tc.runtime)
			if checkErr == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errContains)
			}
			if !strings.Contains(checkErr.Error(), tc.errContains) {
				t.Fatalf("got error %q; want substring %q", checkErr.Error(), tc.errContains)
			}
		})
	}
}

func TestUnifiedDocker_CUDADefaultsMatchBuildScript(t *testing.T) {
	scriptContent := readBuildImageScript(t, "docker/unified/build-image.sh")
	baseContent := readBuildImageScript(t, "docker/unified/base-cuda.Dockerfile")
	runtimeContent := readBuildImageScript(t, "docker/unified/runtime.Dockerfile")

	t.Run("LiveFilesMatch", func(t *testing.T) {
		if err := verifyUnifiedCUDADefaults(scriptContent, baseContent, runtimeContent); err != nil {
			t.Fatalf("live files drift: %v", err)
		}
	})

	t.Run("NegativeMismatchDetection", func(t *testing.T) {
		defaults, err := parseBuildScriptCUDADefaults(scriptContent)
		if err != nil {
			t.Fatalf("failed to parse script defaults: %v", err)
		}
		runCUDADefaultsNegativeCases(t, scriptContent, baseContent, runtimeContent, defaults)
	})
}

func checkNpmArtifactStepPinnedBelow12(rules []renovatePackageRule) error {
	if err := checkRenovateRuleCount(rules); err != nil {
		return err
	}
	var matchingIndices []int
	for idx, r := range rules {
		if slices.Contains(r.MatchManagers, "npm") && r.Constraints != nil && r.Constraints["npm"] == ">=11 <12" {
			matchingIndices = append(matchingIndices, idx)
		}
	}
	if len(matchingIndices) == 0 {
		return fmt.Errorf("expected exactly one rule with matchManagers containing \"npm\" and constraints[\"npm\"] == \">=11 <12\", found 0")
	}
	if len(matchingIndices) > 1 {
		return fmt.Errorf("expected exactly one rule with matchManagers containing \"npm\" and constraints[\"npm\"] == \">=11 <12\", found %d (rule indices: %v)", len(matchingIndices), matchingIndices)
	}
	return nil
}

func checkGoDirectiveBumped(rules []renovatePackageRule) error {
	if err := checkRenovateRuleCount(rules); err != nil {
		return err
	}
	var matchingIndices []int
	for idx, rule := range rules {
		if slices.Contains(rule.MatchManagers, "gomod") &&
			slices.Contains(rule.MatchDepNames, "go") &&
			slices.Contains(rule.MatchDepTypes, "golang") && rule.RangeStrategy == "bump" {
			matchingIndices = append(matchingIndices, idx)
		}
	}
	if len(matchingIndices) != 1 {
		return fmt.Errorf("expected exactly one gomod rule for go with depType golang and rangeStrategy bump, found %d (rule indices: %v)", len(matchingIndices), matchingIndices)
	}
	return nil
}

func TestRenovate_GoDirectiveBumped(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	if err := checkGoDirectiveBumped(cfg.PackageRules); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}

	t.Run("NegativeCases", func(t *testing.T) {
		valid := renovatePackageRule{
			MatchManagers: []string{"gomod"}, MatchDepNames: []string{"go"},
			MatchDepTypes: []string{"golang"}, RangeStrategy: "bump",
		}
		wrongManager, missingDepType, wrongRangeStrategy := valid, valid, valid
		wrongManager.MatchManagers = []string{"npm"}
		missingDepType.MatchDepTypes = nil
		wrongRangeStrategy.RangeStrategy = "replace"
		cases := []struct {
			name  string
			rules []renovatePackageRule
		}{
			{name: "no_rules", rules: nil},
			{name: "wrong_manager", rules: []renovatePackageRule{wrongManager}},
			{name: "missing_dep_type", rules: []renovatePackageRule{missingDepType}},
			{name: "wrong_range_strategy", rules: []renovatePackageRule{wrongRangeStrategy}},
			{name: "duplicate_rules", rules: []renovatePackageRule{valid, valid}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := checkGoDirectiveBumped(tc.rules); err == nil {
					t.Errorf("expected error for negative case %q, got nil", tc.name)
				}
			})
		}
	})
}

func TestRenovate_NpmArtifactStepPinnedBelow12(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	if err := checkNpmArtifactStepPinnedBelow12(cfg.PackageRules); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}

	t.Run("NegativeCases", func(t *testing.T) {
		cases := []struct {
			name  string
			rules []renovatePackageRule
		}{
			{
				name:  "no_rules",
				rules: []renovatePackageRule{},
			},
			{
				name: "wrong_manager",
				rules: []renovatePackageRule{
					{
						MatchManagers: []string{"pip"},
						Constraints:   map[string]string{"npm": ">=11 <12"},
					},
				},
			},
			{
				name: "wrong_constraint_version",
				rules: []renovatePackageRule{
					{
						MatchManagers: []string{"npm"},
						Constraints:   map[string]string{"npm": "<11"},
					},
				},
			},
			{
				name: "missing_constraint_map",
				rules: []renovatePackageRule{
					{
						MatchManagers: []string{"npm"},
					},
				},
			},
			{
				name: "duplicate_rules",
				rules: []renovatePackageRule{
					{
						MatchManagers: []string{"npm"},
						Constraints:   map[string]string{"npm": ">=11 <12"},
					},
					{
						MatchManagers: []string{"npm"},
						Constraints:   map[string]string{"npm": ">=11 <12"},
					},
				},
			},
			{
				name: "open_lower_bound",
				rules: []renovatePackageRule{
					{
						MatchManagers: []string{"npm"},
						Constraints:   map[string]string{"npm": "<12"},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := checkNpmArtifactStepPinnedBelow12(tc.rules); err == nil {
					t.Errorf("expected error for negative case %q, got nil", tc.name)
				}
			})
		}
	})
}

func findMatchingSemgrepPythonRules(rules []renovatePackageRule) ([]renovatePackageRule, error) {
	if err := checkRenovateRuleCount(rules); err != nil {
		return nil, err
	}
	var matching []renovatePackageRule
	for _, rule := range rules {
		if slices.Contains(rule.MatchFileNames, ".github/workflows/semgrep.yml") &&
			slices.Contains(rule.MatchDepNames, "python") {
			matching = append(matching, rule)
		}
	}
	return matching, nil
}

func validateSemgrepPythonRule(rule renovatePackageRule) error {
	if rule.AllowedVersions != "<3.15" {
		return fmt.Errorf("wrong allowedVersions: got %q, want %q", rule.AllowedVersions, "<3.15")
	}
	if !slices.Contains(rule.MatchManagers, "github-actions") {
		return fmt.Errorf("wrong matchManagers: got %v, want github-actions", rule.MatchManagers)
	}
	return nil
}

func detectWrongFileSemgrepPythonRule(rules []renovatePackageRule) error {
	if err := checkRenovateRuleCount(rules); err != nil {
		return err
	}
	for _, rule := range rules {
		if slices.Contains(rule.MatchDepNames, "python") &&
			!slices.Contains(rule.MatchFileNames, ".github/workflows/semgrep.yml") {
			return fmt.Errorf("wrong file: rule for python matches %v, want .github/workflows/semgrep.yml", rule.MatchFileNames)
		}
	}
	return nil
}

func checkSemgrepPythonRule(rules []renovatePackageRule) (renovatePackageRule, error) {
	matching, err := findMatchingSemgrepPythonRules(rules)
	if err != nil {
		return renovatePackageRule{}, err
	}
	if len(matching) > 1 {
		return renovatePackageRule{}, fmt.Errorf("duplicate: found %d matching rules", len(matching))
	}
	if len(matching) == 1 {
		if err := validateSemgrepPythonRule(matching[0]); err != nil {
			return renovatePackageRule{}, err
		}
		return matching[0], nil
	}

	if err := detectWrongFileSemgrepPythonRule(rules); err != nil {
		return renovatePackageRule{}, err
	}

	return renovatePackageRule{}, fmt.Errorf("no rule found matching file .github/workflows/semgrep.yml and dep python")
}

func runSemgrepPythonRuleNegativeCases(t *testing.T) {
	t.Helper()
	validRule := renovatePackageRule{
		Description:     "hold semgrep python",
		MatchManagers:   []string{"github-actions"},
		MatchFileNames:  []string{".github/workflows/semgrep.yml"},
		MatchDepNames:   []string{"python"},
		AllowedVersions: "<3.15",
	}

	cases := []struct {
		name        string
		rules       []renovatePackageRule
		errContains string
	}{
		{
			name:        "no rule",
			rules:       []renovatePackageRule{},
			errContains: "no rule",
		},
		{
			name: "wrong file",
			rules: []renovatePackageRule{
				{
					MatchManagers:   []string{"github-actions"},
					MatchFileNames:  []string{".github/workflows/ci.yml"},
					MatchDepNames:   []string{"python"},
					AllowedVersions: "<3.15",
				},
			},
			errContains: "wrong file",
		},
		{
			name: "wrong allowedVersions",
			rules: []renovatePackageRule{
				{
					MatchManagers:   []string{"github-actions"},
					MatchFileNames:  []string{".github/workflows/semgrep.yml"},
					MatchDepNames:   []string{"python"},
					AllowedVersions: "<3.14",
				},
			},
			errContains: "wrong allowedVersions",
		},
		{
			name: "wrong matchManagers",
			rules: []renovatePackageRule{
				{
					MatchManagers:   []string{"npm"},
					MatchFileNames:  []string{".github/workflows/semgrep.yml"},
					MatchDepNames:   []string{"python"},
					AllowedVersions: "<3.15",
				},
			},
			errContains: "wrong matchManagers",
		},
		{
			name:        "duplicate",
			rules:       []renovatePackageRule{validRule, validRule},
			errContains: "duplicate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := checkSemgrepPythonRule(tc.rules)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errContains)
			}
			if !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("got error %q; want substring %q", err.Error(), tc.errContains)
			}
		})
	}
}

func parseWorkflowPythonVersion(workflowContent string) (string, error) {
	re := regexp.MustCompile(`(?m)^\s*python-version:\s*['"]?([^'"\r\n]+)['"]?`)
	sub := re.FindStringSubmatch(workflowContent)
	if len(sub) < 2 {
		return "", fmt.Errorf("python-version line not found in workflow")
	}
	return sub[1], nil
}

func checkPythonVersionBelow315(versionStr string) error {
	parts := strings.Split(versionStr, ".")
	if len(parts) < 2 {
		return fmt.Errorf("python version %q cannot be parsed as major.minor", versionStr)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return fmt.Errorf("invalid major version in %q: %w", versionStr, err)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return fmt.Errorf("invalid minor version in %q: %w", versionStr, err)
	}
	if major > 3 || (major == 3 && minor >= 15) {
		return fmt.Errorf("python version %q is not below 3.15", versionStr)
	}
	return nil
}

func testLiveRenovateRuleMatches(t *testing.T) {
	t.Helper()
	cfg := loadRenovateConfig(t, "renovate.json")
	rule, err := checkSemgrepPythonRule(cfg.PackageRules)
	if err != nil {
		t.Fatalf("renovate.json rule check failed: %v", err)
	}
	if !slices.Contains(rule.MatchFileNames, ".github/workflows/semgrep.yml") {
		t.Errorf("matchFileNames %v does not contain %q", rule.MatchFileNames, ".github/workflows/semgrep.yml")
	}
	if !slices.Contains(rule.MatchDepNames, "python") {
		t.Errorf("matchDepNames %v does not contain %q", rule.MatchDepNames, "python")
	}
	if rule.AllowedVersions != "<3.15" {
		t.Errorf("allowedVersions = %q; want %q", rule.AllowedVersions, "<3.15")
	}
	if !slices.Contains(rule.MatchManagers, "github-actions") {
		t.Errorf("matchManagers %v does not contain %q", rule.MatchManagers, "github-actions")
	}
}

func testWorkflowPythonVersionBelow315(t *testing.T) {
	t.Helper()
	content, err := os.ReadFile(".github/workflows/semgrep.yml")
	if err != nil {
		t.Fatalf("failed to read .github/workflows/semgrep.yml: %v", err)
	}
	verStr, err := parseWorkflowPythonVersion(string(content))
	if err != nil {
		t.Fatalf("failed to parse python version: %v", err)
	}
	if err := checkPythonVersionBelow315(verStr); err != nil {
		t.Fatalf("python version check failed: %v", err)
	}
}

func TestRenovate_SemgrepWorkflowPythonHeldBelow315(t *testing.T) {
	t.Run("RuleCheckerNegativeCases", func(t *testing.T) {
		runSemgrepPythonRuleNegativeCases(t)
	})

	t.Run("LiveRenovateRuleMatches", func(t *testing.T) {
		testLiveRenovateRuleMatches(t)
	})

	t.Run("WorkflowPythonVersionBelow315", func(t *testing.T) {
		testWorkflowPythonVersionBelow315(t)
	})
}

func findRenovateHold(rules []renovatePackageRule, manager, file, dep string) (int, error) {
	if err := checkRenovateRuleCount(rules); err != nil {
		return -1, err
	}
	hold := -1
	count := 0
	for i, rule := range rules {
		if slices.Equal(rule.MatchManagers, []string{manager}) &&
			slices.Equal(rule.MatchFileNames, []string{file}) &&
			slices.Equal(rule.MatchDepNames, []string{dep}) {
			hold = i
			count++
		}
	}
	if count != 1 {
		return -1, fmt.Errorf("expected one %s rule for %s in %s, found %d", manager, dep, file, count)
	}
	if len(rules[hold].raw) > maxHoldRuleKeys {
		return -1, fmt.Errorf("%s hold has %d keys, more than %d", dep, len(rules[hold].raw), maxHoldRuleKeys)
	}
	for key := range rules[hold].raw {
		switch key {
		case "description", "matchManagers", "matchFileNames", "matchDepNames", "enabled", "allowedVersions":
		default:
			return -1, fmt.Errorf("%s hold must omit %s", dep, key)
		}
	}
	return hold, nil
}

func findNpmHold(rules []renovatePackageRule) (int, error) {
	return findRenovateHold(rules, "renovate-config", "renovate.json", "npm")
}

func findTypescriptHold(rules []renovatePackageRule) (int, error) {
	return findRenovateHold(rules, "npm", "ui/package.json", "typescript")
}

// Later matching rules can override earlier settings. Only the other exact hold may follow.
// https://docs.renovatebot.com/configuration-options/#packagerules
func checkRenovateHoldOrder(rules []renovatePackageRule, hold int, findOther func([]renovatePackageRule) (int, error)) error {
	next := hold + 1
	if next == len(rules) {
		return nil
	}
	other, err := findOther(rules)
	if err != nil {
		return fmt.Errorf("packageRules[%d] follows hold at index %d: %w", next, hold, err)
	}
	if next == other {
		next++
	}
	if next < len(rules) {
		return fmt.Errorf("packageRules[%d] is not a hold and follows hold at index %d", next, hold)
	}
	return nil
}

func checkRenovateConfigNpmHoldNotBumped(rules []renovatePackageRule) error {
	idx, err := findNpmHold(rules)
	if err != nil {
		return err
	}
	rule := rules[idx]
	if rule.Enabled == nil || *rule.Enabled {
		return fmt.Errorf("npm constraint updates in renovate.json must have enabled=false")
	}
	return checkRenovateHoldOrder(rules, idx, findTypescriptHold)
}

func checkUITypescriptSkips70(rules []renovatePackageRule) error {
	idx, err := findTypescriptHold(rules)
	if err != nil {
		return err
	}
	rule := rules[idx]
	if rule.AllowedVersions != `!/^7\.0\./` {
		return fmt.Errorf("UI TypeScript allowedVersions = %q, want to exclude only 7.0.x", rule.AllowedVersions)
	}
	if rule.Enabled != nil && !*rule.Enabled {
		return fmt.Errorf("UI TypeScript updates must remain enabled outside 7.0.x")
	}
	if err := checkReviewedDisablingRules(rules); err != nil {
		return err
	}
	return checkRenovateHoldOrder(rules, idx, findNpmHold)
}

// reviewedDisablingRules lists, by their match selectors, the rules allowed
// to set enabled=false. A new disabling rule could switch the TypeScript hold
// off without the hold noticing, so it fails here until reviewed and listed.
// The praetor engine rule is recognised by shape (only matchPackageNames, all
// naming praetor) because praetorctl adopt owns its package list.
var reviewedDisablingRules = []string{
	`{"matchFileNames":[".devcontainer/devcontainer.json",".devcontainer/Dockerfile.praetor"]}`,
	`{"matchDepNames":["nvidia/cuda"],"matchFileNames":["docker/unified/build-image.sh","docker/unified/base-cuda.Dockerfile","docker/unified/runtime.Dockerfile"],"matchUpdateTypes":["major","minor","patch"]}`,
	`{"matchDepNames":["npm"],"matchFileNames":["renovate.json"],"matchManagers":["renovate-config"]}`,
}

func checkReviewedDisablingRules(rules []renovatePackageRule) error {
	if err := checkRenovateRuleCount(rules); err != nil {
		return err
	}
	for i, rule := range rules {
		if rule.Enabled == nil || *rule.Enabled || isPraetorEngineRule(rule) {
			continue
		}
		sig, err := ruleSelectorSignature(rule)
		if err != nil {
			return fmt.Errorf("packageRules[%d]: %w", i, err)
		}
		if !slices.Contains(reviewedDisablingRules, sig) {
			return fmt.Errorf("packageRules[%d] sets enabled=false and is not a reviewed disabling rule: %s", i, sig)
		}
	}
	return nil
}

func isPraetorEngineRule(rule renovatePackageRule) bool {
	if len(rule.MatchPackageNames) == 0 || len(rule.raw) > maxHoldRuleKeys ||
		len(rule.MatchManagers)+len(rule.MatchFileNames)+len(rule.MatchDepNames)+len(rule.MatchDepTypes)+len(rule.MatchUpdateTypes) > 0 {
		return false
	}
	for key := range rule.raw {
		if strings.HasPrefix(key, "match") && key != "matchPackageNames" {
			return false
		}
	}
	if len(rule.MatchPackageNames) > maxHoldRuleKeys {
		return false
	}
	for _, name := range rule.MatchPackageNames {
		if !praetorEnginePackage.MatchString(name) {
			return false
		}
	}
	return true
}

// praetorEnginePackage matches the engine's module and repository names as
// praetorctl adopt writes them: an optional github.com/ host, a known owner,
// praetor, and either nothing, the /** subtree or one /cmd/<name> binary.
var praetorEnginePackage = regexp.MustCompile(`^(github\.com/)?(cordanaLLM|tekmora)/praetor(/\*\*|/cmd/[a-z]+)?$`)

func ruleSelectorSignature(rule renovatePackageRule) (string, error) {
	if len(rule.raw) > maxHoldRuleKeys {
		return "", fmt.Errorf("rule has %d keys, more than %d", len(rule.raw), maxHoldRuleKeys)
	}
	selectors := make(map[string]any, len(rule.raw))
	for key, value := range rule.raw {
		if !strings.HasPrefix(key, "match") {
			continue
		}
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			return "", fmt.Errorf("decode %s: %w", key, err)
		}
		selectors[key] = decoded
	}
	data, err := json.Marshal(selectors)
	if err != nil {
		return "", fmt.Errorf("encode selectors: %w", err)
	}
	return string(data), nil
}

func runHoldOrderCases(t *testing.T, check func([]renovatePackageRule) error, rules []renovatePackageRule) {
	t.Helper()
	if len(rules) < 2 {
		t.Fatal("expected both holds in renovate.json")
	}
	extra := renovatePackageRule{MatchPackageNames: []string{"@(typescript|other)"}, AllowedVersions: "<8"}
	t.Run("before_holds", func(t *testing.T) {
		if err := check(slices.Insert(slices.Clone(rules), len(rules)-2, extra)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("after_holds", func(t *testing.T) {
		err := check(append(slices.Clone(rules), extra))
		want := fmt.Sprintf("packageRules[%d]", len(rules))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want first non-hold at %s", err, want)
		}
	})
}

func TestRenovate_RuleBetweenHolds(t *testing.T) {
	rules := loadRenovateConfig(t, "renovate.json").PackageRules
	npm, err := findNpmHold(rules)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := findTypescriptHold(rules)
	if err != nil {
		t.Fatal(err)
	}
	unrelated := renovatePackageRule{MatchManagers: []string{"gomod"}, Enabled: new(false)}
	err = checkRenovateConfigNpmHoldNotBumped([]renovatePackageRule{rules[npm], unrelated, rules[ts]})
	if err == nil || !strings.Contains(err.Error(), "packageRules[1]") {
		t.Errorf("got %v, want first non-hold at packageRules[1]", err)
	}
}

func decodeHoldWithSelector(t *testing.T, valid renovatePackageRule, selector, value string) renovatePackageRule {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"matchManagers":   valid.MatchManagers,
		"matchFileNames":  valid.MatchFileNames,
		"matchDepNames":   valid.MatchDepNames,
		"enabled":         valid.Enabled,
		"allowedVersions": valid.AllowedVersions,
		selector:          []string{value},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rule renovatePackageRule
	if err := json.Unmarshal(data, &rule); err != nil {
		t.Fatal(err)
	}
	return rule
}

func runHoldSelectorCases(t *testing.T, check func([]renovatePackageRule) error, valid renovatePackageRule) {
	t.Helper()
	for _, tc := range []struct {
		selector string
		value    string
	}{
		{"matchPackageNames", "unrelated"},
		{"matchUpdateTypes", "major"},
		{"matchDepTypes", "dependencies"},
		{"matchDatasources", "docker"},
		{"matchFoo", "x"},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			rule := decodeHoldWithSelector(t, valid, tc.selector, tc.value)
			if err := check([]renovatePackageRule{rule}); err == nil || !strings.Contains(err.Error(), tc.selector) {
				t.Errorf("got %v, want error naming %s", err, tc.selector)
			}
		})
	}
}

func runHoldNegativeCases(t *testing.T, check func([]renovatePackageRule) error, valid renovatePackageRule) {
	t.Helper()
	runHoldSelectorCases(t, check, valid)
	t.Run("too_many_rules", func(t *testing.T) {
		rules := slices.Repeat([]renovatePackageRule{valid}, maxRenovatePackageRules+1)
		want := fmt.Sprintf("found %d Renovate package rules, maximum is %d", len(rules), maxRenovatePackageRules)
		if err := check(rules); err == nil || err.Error() != want {
			t.Errorf("got %v, want %q", err, want)
		}
	})
	t.Run("at_rule_limit", func(t *testing.T) {
		rules := make([]renovatePackageRule, maxRenovatePackageRules)
		rules[len(rules)-1] = valid
		if err := check(rules); err != nil {
			t.Fatal(err)
		}
	})
	wrongManager, wrongFile, wrongDep := valid, valid, valid
	wrongManager.MatchManagers = []string{"pip"}
	wrongFile.MatchFileNames = []string{"other.json"}
	wrongDep.MatchDepNames = []string{"other"}
	cases := []struct {
		name  string
		rules []renovatePackageRule
	}{
		{"no_rule", nil},
		{"wrong_manager", []renovatePackageRule{wrongManager}},
		{"wrong_file", []renovatePackageRule{wrongFile}},
		{"wrong_dep", []renovatePackageRule{wrongDep}},
		{"duplicate_rule", []renovatePackageRule{valid, valid}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := check(tc.rules); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

func TestRenovate_RenovateConfigNpmHoldNotBumped(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	if err := checkRenovateConfigNpmHoldNotBumped(cfg.PackageRules); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}
	runHoldOrderCases(t, checkRenovateConfigNpmHoldNotBumped, cfg.PackageRules)
	t.Run("NegativeCases", func(t *testing.T) {
		rule := renovatePackageRule{
			MatchManagers:  []string{"renovate-config"},
			MatchFileNames: []string{"renovate.json"},
			MatchDepNames:  []string{"npm"},
			Enabled:        new(false),
		}
		runHoldNegativeCases(t, checkRenovateConfigNpmHoldNotBumped, rule)
		for _, enabled := range []*bool{new(true), nil} {
			rule.Enabled = enabled
			if err := checkRenovateConfigNpmHoldNotBumped([]renovatePackageRule{rule}); err == nil {
				t.Error("accepted enabled or missing npm hold flag")
			}
		}
	})
}

func TestRenovate_UITypescriptSkips70(t *testing.T) {
	cfg := loadRenovateConfig(t, "renovate.json")
	if err := checkUITypescriptSkips70(cfg.PackageRules); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}
	runHoldOrderCases(t, checkUITypescriptSkips70, cfg.PackageRules)
	t.Run("NegativeCases", func(t *testing.T) {
		rule := renovatePackageRule{
			MatchManagers:   []string{"npm"},
			MatchFileNames:  []string{"ui/package.json"},
			MatchDepNames:   []string{"typescript"},
			AllowedVersions: `!/^7\.0\./`,
		}
		runHoldNegativeCases(t, checkUITypescriptSkips70, rule)
		disabled := rule
		disabled.Enabled = new(false)
		if err := checkUITypescriptSkips70([]renovatePackageRule{disabled}); err == nil {
			t.Error("accepted disabled TypeScript updates")
		}
		for _, versions := range []string{"<8", "<7", ""} {
			rule.AllowedVersions = versions
			if err := checkUITypescriptSkips70([]renovatePackageRule{rule}); err == nil {
				t.Errorf("accepted allowedVersions %q", versions)
			}
		}
	})
}

func TestRenovate_UnreviewedDisablingRule(t *testing.T) {
	rules := loadRenovateConfig(t, "renovate.json").PackageRules
	for _, tc := range []struct {
		name string
		rule renovatePackageRule
	}{
		{"typescript_off", renovatePackageRule{MatchFileNames: []string{"ui/package.json"}, MatchDepNames: []string{"typescript"}, Enabled: new(false)}},
		{"pattern_off", renovatePackageRule{MatchPackageNames: []string{"*"}, Enabled: new(false)}},
		{"praetor_plus_other", renovatePackageRule{MatchPackageNames: []string{"cordanaLLM/praetor", "typescript"}, Enabled: new(false)}},
		{"praetor_regex", renovatePackageRule{MatchPackageNames: []string{"/praetor|^typescript$/"}, Enabled: new(false)}},
		{"praetor_glob", renovatePackageRule{MatchPackageNames: []string{"cordanaLLM/praetor*"}, Enabled: new(false)}},
		{"too_many_names", renovatePackageRule{MatchPackageNames: slices.Repeat([]string{"cordanaLLM/praetor"}, maxHoldRuleKeys+1), Enabled: new(false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkUITypescriptSkips70(slices.Insert(slices.Clone(rules), 0, tc.rule))
			if err == nil || !strings.Contains(err.Error(), "not a reviewed disabling rule") {
				t.Errorf("got %v, want an unreviewed disabling rule error", err)
			}
		})
	}
}

func TestRenovate_HoldRuleKeyCap(t *testing.T) {
	rules := loadRenovateConfig(t, "renovate.json").PackageRules
	idx, err := findTypescriptHold(rules)
	if err != nil {
		t.Fatal(err)
	}
	broken := slices.Clone(rules)
	raw := make(map[string]json.RawMessage, maxHoldRuleKeys+1)
	for i := range maxHoldRuleKeys + 1 {
		raw[fmt.Sprintf("description%d", i)] = json.RawMessage(`""`)
	}
	broken[idx].raw = raw
	if _, err := findTypescriptHold(broken); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("got %v, want a key-cap error", err)
	}
}
