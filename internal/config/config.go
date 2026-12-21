// Package config resolves settings without starting processes or creating state.
package config

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Named zones work in minimal containers too.

	"go.yaml.in/yaml/v3"
)

// BuildOpts contains metadata injected at link time.
type BuildOpts struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
}

// Platform is the binary's operating system and architecture.
type Platform struct {
	OS   string
	Arch string
}

// CurrentPlatform is the only place that reads the runtime platform.
func CurrentPlatform() Platform { return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH} }

// Input contains invocation context and already-resolved flag/environment values.
// Nil means absent; an explicitly empty value is an error. Paths are not expanded
// through a shell. UserConfigDir is the directory containing the noon directory.
type Input struct {
	CWD             string
	UserConfigDir   string
	User            bool
	Project         *string
	File            *string
	Timezone        *string
	StateDir        *string
	StateDirDefault string
	Platform        *Platform
}

// Config is a read-only snapshot. Sources are ordered from lowest to highest priority.
type Config struct {
	Project        string                  `json:"project"`
	ConfigFile     *string                 `json:"-"`
	Timezone       string                  `json:"timezone"`
	StateDir       string                  `json:"state_dir"`
	Sources        []string                `json:"sources"`
	Jobs           map[string]Job          `json:"-"`
	Agents         map[string]AgentProfile `json:"-"`
	VarsFiles      []VarsFile              `json:"-"`
	DefaultAgent   string                  `json:"default_agent"`
	Platform       Platform                `json:"-"`
	Serve          Serve                   `json:"-"`
	Hooks          `json:"-"`
	sharedTimezone string
}

// SharedTimezone returns the explicit timezone set by an approval-gated file
// (noon.yaml or --config), or empty when none was declared there.
func (cfg Config) SharedTimezone() string { return cfg.sharedTimezone }

// Load applies defaults, user settings, project settings, and invocation overrides.
// An explicit File replaces all automatic file loading, not invocation overrides.
func Load(input Input) (Config, error) { return load(input, false, nil) }

// LoadWithFileOverride loads every normal layer while substituting in-memory bytes
// for one selected source. It never writes the candidate file.
func LoadWithFileOverride(input Input, path string, data []byte) (Config, error) {
	absolute, err := filepath.Abs(resolvePath(input.CWD, path))
	if err != nil {
		return Config{}, err
	}
	return load(input, false, &fileOverride{path: filepath.Clean(absolute), data: data})
}

// LoadForDisable resolves only the checkout and state location. Project manifests
// cannot set state_dir, so broken or missing jobs must never prevent revocation.
// An explicit state-dir also permits recovery from a broken explicit/user file.
func LoadForDisable(input Input) (Config, error) { return load(input, true, nil) }

// LoadForMissingProject is LoadForDisable for an explicit project directory that no
// longer exists. The project is the deepest existing ancestor with symlinks resolved
// plus the missing elements, matching the canonical path recorded at enable time.
// ok is false when the directory exists or is not explicit.
func LoadForMissingProject(input Input) (cfg Config, ok bool, err error) {
	if input.User || input.Project == nil || *input.Project == "" {
		return Config{}, false, nil
	}
	path, err := filepath.Abs(resolvePath(input.CWD, *input.Project))
	if err != nil {
		return Config{}, false, err
	}
	dir, missing := path, []string(nil)
	for {
		if _, err := os.Lstat(dir); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return Config{}, false, err
		}
		if filepath.Dir(dir) == dir {
			return Config{}, false, nil
		}
		missing = append([]string{filepath.Base(dir)}, missing...)
		dir = filepath.Dir(dir)
	}
	if len(missing) == 0 {
		return Config{}, false, nil
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return Config{}, false, err
	}
	cfg, err = loadProject(input, filepath.Join(append([]string{dir}, missing...)...), true, nil)
	return cfg, err == nil, err
}

type fileOverride struct {
	path string
	data []byte
}

func load(input Input, stateOnly bool, override *fileOverride) (Config, error) {
	project, err := ProjectDir(input)
	if err != nil {
		return Config{}, err
	}
	return loadProject(input, project, stateOnly, override)
}

func loadProject(input Input, project string, stateOnly bool, override *fileOverride) (Config, error) {
	var err error
	userProject := IsUserProject(project, input.UserConfigDir)
	if userProject && input.File != nil {
		return Config{}, errors.New("the user project cannot use an explicit --config file")
	}
	stateDefault := input.StateDirDefault
	if stateDefault == "" {
		stateHome := os.Getenv("XDG_STATE_HOME")
		if stateHome == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return Config{}, err
			}
			stateHome = filepath.Join(home, ".local", "state")
		} else if !filepath.IsAbs(stateHome) {
			return Config{}, errors.New("XDG_STATE_HOME must be absolute")
		}
		stateDefault = filepath.Join(stateHome, "noon")
	}
	platform := CurrentPlatform()
	if input.Platform != nil {
		platform = *input.Platform
	}
	cfg := Config{Project: project, Timezone: "Local", StateDir: stateDefault, Sources: []string{}, Jobs: make(map[string]Job), Agents: BuiltInAgents(), Serve: Serve{MaxConcurrentRuns: DefaultMaxConcurrentRuns}, Platform: platform}
	userFile := filepath.Join(input.UserConfigDir, "noon", "config.yaml")
	if userProject {
		userFile = filepath.Join(project, "config.yaml")
	}
	if !stateOnly && input.UserConfigDir != "" && !userProject {
		user, err := validateUserConfig(userFile, input.UserConfigDir, stateDefault, override)
		if err != nil {
			return Config{}, err
		}
		// Listener settings always come from user config, even beside --config.
		cfg.Serve = user.Serve
		if input.File != nil {
			cfg.VarsFiles = append(cfg.VarsFiles, user.VarsFiles...)
		} else {
			cfg.Timezone = user.Timezone
			cfg.StateDir = user.StateDir
			cfg.DefaultAgent = user.DefaultAgent
			cfg.Hooks = user.Hooks
			cfg.Agents = user.Agents
			cfg.VarsFiles = append(cfg.VarsFiles, user.VarsFiles...)
			cfg.Sources = append(cfg.Sources, user.Sources...)
		}
	}
	if stateOnly && input.StateDir != nil {
		// The state location is explicit; no configuration file is needed.
	} else if userProject {
		if err := cfg.applyFile(userFile, true, "user", userFile, stateOnly, override, !stateOnly); err != nil {
			return Config{}, err
		}
	} else if input.File != nil {
		if *input.File == "" {
			return Config{}, errors.New("config path must not be empty")
		}
		file, err := filepath.Abs(resolvePath(input.CWD, *input.File))
		if err != nil {
			return Config{}, err
		}
		cfg.ConfigFile = &file
		if err := cfg.applyFile(file, false, "explicit", userFile, stateOnly, override, true); err != nil {
			return Config{}, err
		}
	} else {
		var paths []string
		if stateOnly && input.UserConfigDir != "" {
			paths = append(paths, userFile)
		}
		paths = append(paths, filepath.Join(project, "noon.yaml"))
		local, fragments := "", []string(nil)
		if !stateOnly {
			if local, err = LocalPath(project); err != nil {
				return Config{}, err
			}
			if _, fragments, err = FragmentPaths(project); err != nil {
				return Config{}, err
			}
			paths = append(paths, fragments...)
			if local != "" {
				paths = append(paths, local)
			}
		}
		for i, path := range paths {
			kind := "shared"
			if stateOnly && input.UserConfigDir != "" && i == 0 {
				kind = "user"
			} else if path == local {
				kind = "local"
			} else if slices.Contains(fragments, path) {
				kind = "fragment"
			}
			if stateOnly && kind != "user" {
				continue
			}
			if kind == "local" || kind == "fragment" {
				if err := refuseWorkTreeTarget(path, project); err != nil {
					return Config{}, err
				}
			}
			includeJobs := kind != "user"
			if err := cfg.applyFile(path, true, kind, userFile, stateOnly, override, includeJobs); err != nil {
				return Config{}, err
			}
		}
	}
	if input.Timezone != nil {
		if err := validTimezone(*input.Timezone); err != nil {
			return Config{}, err
		}
		cfg.Timezone = *input.Timezone
	}
	if err := cfg.resolveJobs(); err != nil {
		return Config{}, err
	}
	if input.StateDir != nil {
		if strings.TrimSpace(*input.StateDir) == "" {
			return Config{}, errors.New("state-dir must not be empty")
		}
		cfg.StateDir = resolvePath(input.CWD, *input.StateDir)
	}
	return cfg, nil
}

// ProjectDir selects the user config directory, an explicit directory, or discovers
// the nearest config/Git boundary. A Git boundary can be a worktree .git file.
// No config is executed.
func ProjectDir(input Input) (string, error) {
	if input.User {
		if input.Project != nil {
			return "", errors.New("--user conflicts with --project")
		}
		return UserProjectDir(input.UserConfigDir)
	}
	start := input.CWD
	if input.Project != nil {
		if *input.Project == "" {
			return "", errors.New("project directory must not be empty")
		}
		start = resolvePath(input.CWD, *input.Project)
	}
	start, err := filepath.Abs(start)
	if err != nil {
		return "", fmt.Errorf("project: %w", err)
	}
	start, err = filepath.EvalSymlinks(start)
	if err != nil {
		return "", fmt.Errorf("project: %w", err)
	}
	info, err := os.Stat(start)
	if err != nil {
		return "", fmt.Errorf("project: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project %s is not a directory", start)
	}
	if input.Project != nil {
		return start, nil
	}
	for dir := start; ; dir = filepath.Dir(dir) {
		for _, name := range []string{"noon.yaml", ".git"} {
			_, err := os.Lstat(filepath.Join(dir, name))
			if err == nil {
				return dir, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("discover project: %w", err)
			}
		}
		if filepath.Dir(dir) == dir {
			return start, nil
		}
	}
}

// UserProjectDir returns the canonical user project root without creating it.
// UserConfigDir is the XDG config home; the project's files live in its noon child.
func UserProjectDir(userConfigDir string) (string, error) {
	if userConfigDir == "" {
		userConfigDir = os.Getenv("XDG_CONFIG_HOME")
		if userConfigDir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			userConfigDir = filepath.Join(home, ".config")
		}
	}
	if !filepath.IsAbs(userConfigDir) {
		return "", errors.New("XDG_CONFIG_HOME must be absolute")
	}
	return canonicalPath(filepath.Join(userConfigDir, "noon"))
}

// IsUserProject compares a selected project with its canonical user config root.
func IsUserProject(project, userConfigDir string) bool {
	userProject, err := UserProjectDir(userConfigDir)
	if err != nil {
		return false
	}
	canonical, err := canonicalPath(project)
	return err == nil && canonical == userProject
}

func canonicalPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := filepath.Clean(absolute)
	var suffix []string
	for {
		resolved, resolveErr := filepath.EvalSymlinks(current)
		if resolveErr == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", resolveErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(absolute), nil
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func validateUserConfig(path, userConfigDir, stateDefault string, override *fileOverride) (Config, error) {
	project, err := UserProjectDir(userConfigDir)
	if err != nil {
		return Config{}, err
	}
	validation := Config{Project: project, Timezone: "Local", StateDir: stateDefault, Jobs: make(map[string]Job), Agents: BuiltInAgents(), Serve: Serve{MaxConcurrentRuns: DefaultMaxConcurrentRuns}}
	if err := validation.applyFile(path, true, "user", path, false, override, true); err != nil {
		return Config{}, err
	}
	if err := validation.resolveJobs(); err != nil {
		return Config{}, err
	}
	return validation, nil
}

func (cfg *Config) applyFile(path string, optional bool, kind, userConfigPath string, stateOnly bool, override *fileOverride, includeJobs bool) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	const maxSize = 1024 * 1024
	var data []byte
	if override != nil && filepath.Clean(path) == override.path {
		data = override.data
	} else {
		file, err := os.Open(path)
		if optional && errors.Is(err, os.ErrNotExist) {
			// A dangling symlink is a broken config, not an absent optional file.
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("config %s: %w", path, err)
		}
		defer file.Close()
		data, err = io.ReadAll(io.LimitReader(file, maxSize+1))
		if err != nil {
			return fmt.Errorf("config %s: %w", path, err)
		}
	}
	if len(data) > maxSize {
		return fmt.Errorf("config %s: exceeds 1 MiB", path)
	}
	values, err := parse(data)
	if err != nil {
		var diagnostic *yamlDiagnostic
		if errors.As(err, &diagnostic) && diagnostic.line > 0 {
			return fmt.Errorf("config %s:%d: %w", path, diagnostic.line, err)
		}
		return fmt.Errorf("config %s: %w", path, err)
	}
	if stateOnly {
		for key := range values {
			if key != "state_dir" && (key != "serve" || kind != "user") {
				delete(values, key)
			}
		}
	} else {
		varsProject := cfg.Project
		if kind == "user" {
			varsProject = filepath.Dir(userConfigPath)
		}
		varsFile, err := expandDocument(path, varsProject, values, kind == "user" || kind == "local" || kind == "fragment")
		if err != nil {
			return err
		}
		if varsFile.Configured != "" {
			cfg.VarsFiles = append(cfg.VarsFiles, varsFile)
		}
	}
	if kind == "fragment" {
		for _, key := range slices.Sorted(maps.Keys(values)) {
			node := values[key]
			switch key {
			case "version", "vars_file", "definitions", "jobs":
			case "timezone", "default_agent":
				return jobError(path, node, key, "not allowed in .git/noon.d fragments; set it in .git/noon.yaml")
			default:
				return jobError(path, node, key, "not allowed in .git/noon.d fragments; set it in user config "+userConfigPath)
			}
		}
	}
	for _, field := range hookFields {
		node, ok := values[field]
		if !ok {
			continue
		}
		if kind != "user" && kind != "explicit" {
			return jobError(path, node, field, "allowed only in user config or --config files")
		}
		command, err := parseCommand(path, field, node, true)
		if err != nil {
			return err
		}
		cfg.Hooks.set(field, command)
	}
	if node, ok := values["timezone"]; ok {
		value := node.Value
		if err := validTimezone(value); err != nil {
			return fmt.Errorf("config %s: %w", path, err)
		}
		cfg.Timezone = value
		if kind == "shared" || kind == "explicit" {
			cfg.sharedTimezone = value
		}
	}
	if node, ok := values["state_dir"]; ok {
		if kind != "user" && kind != "explicit" {
			return fmt.Errorf("config %s: state_dir is allowed only in user config %s or an explicit --config file", path, userConfigPath)
		}
		value := node.Value
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("config %s: state_dir must not be empty", path)
		}
		cfg.StateDir = resolvePath(filepath.Dir(path), value)
	}
	if node, ok := values["default_agent"]; ok {
		if kind != "user" && kind != "local" && kind != "explicit" {
			return jobError(path, node, "default_agent", "allowed only in user config, .git/noon.yaml, or --config files")
		}
		value := node.Value
		if strings.TrimSpace(value) == "" {
			return jobError(path, node, "default_agent", "must not be empty")
		}
		cfg.DefaultAgent = value
	}
	if node, ok := values["serve"]; ok {
		if kind != "user" {
			return jobError(path, node, "serve", "allowed only in user config "+userConfigPath)
		}
		if err := cfg.applyServe(path, node, !stateOnly); err != nil {
			return err
		}
	}
	if node, ok := values["agents"]; ok {
		if kind != "user" && kind != "explicit" {
			return jobError(path, node, "agents", "allowed only in user config or --config files")
		}
		if err := cfg.applyAgents(path, node, kind == "explicit"); err != nil {
			return err
		}
	}
	if jobs, ok := values["jobs"]; ok && includeJobs {
		if err := cfg.applyJobs(path, kind, jobs); err != nil {
			return err
		}
	}
	cfg.Sources = append(cfg.Sources, path)
	return nil
}

type yamlDiagnostic struct {
	line    int
	message string
}

func (e *yamlDiagnostic) Error() string { return e.message }

func safeYAMLLine(err error) int {
	message := err.Error()
	index := strings.Index(message, "line ")
	if index < 0 {
		return 0
	}
	text := message[index+len("line "):]
	end := 0
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	line, parseErr := strconv.Atoi(text[:end])
	if parseErr != nil || line < 1 {
		return 0
	}
	return line
}

// parse accepts only the implemented settings and job schema. Unknown fields,
// duplicate keys, nulls, and trailing documents cannot silently hide errors.
func parse(data []byte) (map[string]*yaml.Node, error) {
	if len(data) == 0 {
		return map[string]*yaml.Node{}, nil
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		// Decoder diagnostics can quote raw environment values (for example an
		// unknown anchor). Keep only a numeric line; never forward their text.
		return nil, &yamlDiagnostic{line: safeYAMLLine(err), message: "invalid YAML: expected one mapping; check syntax and file-local alias references"}
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, &yamlDiagnostic{line: 1, message: "expected a YAML mapping"}
	}
	values := make(map[string]*yaml.Node)
	root, err := resolveYAML(doc.Content[0])
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, &yamlDiagnostic{line: key.Line, message: "configuration keys must be strings"}
		}
		if _, exists := values[key.Value]; exists {
			return nil, &yamlDiagnostic{line: key.Line, message: fmt.Sprintf("duplicate field %q", key.Value)}
		}
		switch key.Value {
		case "version":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!int" || value.Value != "1" {
				return nil, &yamlDiagnostic{line: value.Line, message: "version must be 1"}
			}
		case "definitions":
			if value.Kind != yaml.MappingNode {
				return nil, &yamlDiagnostic{line: value.Line, message: "definitions must be a mapping"}
			}
		case "agents":
			// The profile schema is validated with source and YAML-path diagnostics below.
		case "default_agent":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return nil, &yamlDiagnostic{line: value.Line, message: "default_agent must be a string"}
			}
		case "serve":
			// Listener settings are user-only and validated with source lines in applyFile.
		case "on_success", "on_failure", "on_noop", "on_incomplete":
			// Hook commands retain source-aware diagnostics in applyFile.
		case "jobs":
			// Nested job validation retains source lines and YAML paths.
		case "timezone", "state_dir", "vars_file":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return nil, &yamlDiagnostic{line: value.Line, message: fmt.Sprintf("%s must be a string", key.Value)}
			}
		default:
			return nil, &yamlDiagnostic{line: key.Line, message: fmt.Sprintf("unknown field %q", key.Value)}
		}
		values[key.Value] = value
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected exactly one YAML document")
	}
	return values, nil
}

func validTimezone(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("timezone must not be empty")
	}
	if _, err := time.LoadLocation(value); err != nil {
		return fmt.Errorf("timezone %q: %w", value, err)
	}
	return nil
}

// LocalPath returns the project's private config, noon.yaml in the common Git
// directory that linked worktrees share, or "" when the project has no .git.
// Git refuses to check out paths inside that directory, so repository content
// cannot supply private, approval-free jobs. Only .git and commondir are read;
// git never runs.
func LocalPath(project string) (string, error) {
	common, err := gitCommonDir(project)
	if err != nil || common == "" {
		return "", err
	}
	return filepath.Join(common, "noon.yaml"), nil
}

// FragmentPaths returns the private fragment directory beside LocalPath and its
// *.yaml entries in load (lexical) order. Hidden entries, other names, and
// subdirectories are ignored; a missing directory has no fragments.
func FragmentPaths(project string) (string, []string, error) {
	common, err := gitCommonDir(project)
	if err != nil || common == "" {
		return "", nil, err
	}
	dir := filepath.Join(common, "noon.d")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return dir, nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("config %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	return dir, files, nil
}

// refuseWorkTreeTarget keeps committed content from becoming approval-free
// private config through a symlinked file or directory.
func refuseWorkTreeTarget(path, project string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil // Absent files are optional; dangling links fail when read.
	}
	common, err := gitCommonDir(project)
	if err != nil || common == "" {
		return err
	}
	if real, err := filepath.EvalSymlinks(common); err == nil {
		common = real
	}
	if within(resolved, common) {
		return nil
	}
	roots := []string{project}
	if filepath.Base(common) == ".git" {
		roots = append(roots, filepath.Dir(common)) // The main checkout of a linked worktree.
	}
	for _, root := range roots {
		if within(resolved, root) {
			return fmt.Errorf("config %s: resolves to %s inside the working tree; private config must not come from repository content", path, resolved)
		}
	}
	return nil
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ContainProjectPath verifies that configured is a relative path that stays
// within project both lexically and after resolving symlinks (including
// dangling symlinks and existing ancestor symlinks). It returns the resolved
// path within canonical project, or the cleaned relative path when project is
// empty.
func ContainProjectPath(project, configured string) (string, error) {
	if strings.TrimSpace(configured) == "" || strings.ContainsRune(configured, 0) {
		return "", errors.New("must be a non-empty path without NUL")
	}
	if filepath.IsAbs(configured) {
		return "", errors.New("must be a relative path within the project root")
	}
	cleaned := filepath.Clean(configured)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("must stay within the project root")
	}
	if project == "" {
		return cleaned, nil
	}
	root, err := canonicalPath(project)
	if err != nil {
		return "", err
	}
	resolved, err := resolvePathWithSymlinks(filepath.Join(root, cleaned), 40)
	if err != nil {
		return "", err
	}
	if !within(resolved, root) {
		return "", errors.New("must stay within the project root")
	}
	return resolved, nil
}

func resolvePathWithSymlinks(path string, maxLinks int) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := filepath.Clean(absolute)
	var suffix []string
	for {
		resolved, resolveErr := filepath.EvalSymlinks(current)
		if resolveErr == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", resolveErr
		}
		if info, lstatErr := os.Lstat(current); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if maxLinks <= 0 {
				return "", errors.New("too many levels of symbolic links")
			}
			target, readErr := os.Readlink(current)
			if readErr != nil {
				return "", readErr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(current), target)
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				target = filepath.Join(target, suffix[i])
			}
			return resolvePathWithSymlinks(target, maxLinks-1)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(absolute), nil
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

// gitCommonDir returns the Git directory that linked worktrees share, or ""
// when the project has no .git.
func gitCommonDir(project string) (string, error) {
	marker := filepath.Join(project, ".git")
	info, err := os.Stat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("git directory %s: %w", marker, err)
	}
	gitDir := marker
	if !info.IsDir() {
		line, err := readGitPointer(marker)
		target, ok := strings.CutPrefix(line, "gitdir: ")
		if err == nil && (!ok || target == "") {
			err = errors.New("want a gitdir: line")
		}
		if err != nil {
			return "", fmt.Errorf("git directory %s: %w", marker, err)
		}
		gitDir = resolvePath(project, target)
	}
	// Linked worktrees name the shared directory in commondir; others are it.
	common, err := readGitPointer(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, os.ErrNotExist) {
		return gitDir, nil
	}
	if err == nil && common == "" {
		err = errors.New("empty")
	}
	if err != nil {
		return "", fmt.Errorf("git directory %s: commondir: %w", gitDir, err)
	}
	return resolvePath(gitDir, common), nil
}

func readGitPointer(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	const maxSize = 4096
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSize {
		return "", errors.New("exceeds 4 KiB")
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func resolvePath(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}
