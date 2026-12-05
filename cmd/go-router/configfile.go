package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/codeasier/go-router/internal/nodeconfig"
)

// configFileFlag names the startup configuration file. It is deliberately not
// the managed node artifact (-config): that artifact is published through the
// management API and carries providers and models, while this file carries
// serving configuration only.
const configFileFlag = "config-file"

// maxConfigurationFileBytes bounds the startup configuration file, like the
// managed artifact.
const maxConfigurationFileBytes = nodeconfig.MaxConfigBytes

// configurationSources records where the effective configuration came from.
type configurationSources struct {
	FilePath  string
	FileFlags []string
	EnvFlags  []string
}

// applyConfiguration resolves the startup configuration file and the
// environment overrides in precedence order:
//
//	command-line flag  >  GO_ROUTER_<FLAG>  >  configuration file  >  default
//
// Only allowlisted serving flags may come from the environment or the file, and
// the file may not name itself. Every failure stops the node before anything is
// opened, and no diagnostic echoes a configured value.
func applyConfiguration(fset *flag.FlagSet) (configurationSources, error) {
	explicit := map[string]bool{}
	fset.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	sources := configurationSources{FileFlags: []string{}, EnvFlags: []string{}}

	path := ""
	if f := fset.Lookup(configFileFlag); f != nil {
		path = f.Value.String()
	}
	if !explicit[configFileFlag] {
		if raw, ok := os.LookupEnv(envName(configFileFlag)); ok {
			path = raw
		}
	}
	if path != "" {
		values, err := loadConfigurationFile(path)
		if err != nil {
			return sources, err
		}
		applied, err := applyFileValues(fset, explicit, values)
		if err != nil {
			return sources, err
		}
		sources.FilePath = path
		sources.FileFlags = applied
	}

	applied, err := applyEnvironmentOverrides(fset, explicit)
	if err != nil {
		return sources, err
	}
	sources.EnvFlags = applied
	return sources, nil
}

// applyFileValues applies parsed file values to flags the command line did not
// set. A key outside the allowlist, an action flag and the file's own path are
// refused rather than ignored.
func applyFileValues(fset *flag.FlagSet, explicit map[string]bool, values map[string]string) ([]string, error) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	applied := []string{}
	for _, key := range keys {
		if key == configFileFlag {
			return nil, fmt.Errorf("configuration file cannot set %s", configFileFlag)
		}
		if !environmentFlags[key] {
			return nil, fmt.Errorf("unsupported key in configuration file: %s", key)
		}
		if explicit[key] {
			continue
		}
		if fset.Lookup(key) == nil {
			return nil, fmt.Errorf("unknown flag in configuration file: %s", key)
		}
		if err := fset.Set(key, values[key]); err != nil {
			return nil, fmt.Errorf("invalid value for %s in the configuration file", key)
		}
		applied = append(applied, key)
	}
	return applied, nil
}

// loadConfigurationFile reads one YAML document of scalar flag values. It
// refuses a non-regular file, an oversized file, a second document, a duplicate
// key, a non-scalar value and a null value. Errors name the key, never a value.
func loadConfigurationFile(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read the configuration file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("configuration file must be a regular file")
	}
	if info.Size() > maxConfigurationFileBytes {
		return nil, errors.New("configuration file exceeds the size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxConfigurationFileBytes+1))
	if err != nil {
		return nil, errors.New("cannot read the configuration file")
	}
	if len(raw) > maxConfigurationFileBytes {
		return nil, errors.New("configuration file exceeds the size limit")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, errors.New("configuration file is not valid YAML")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("configuration file must contain exactly one document")
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("configuration file must be a mapping of flag names to values")
	}
	mapping := document.Content[0]
	values := map[string]string{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode, valueNode := mapping.Content[i], mapping.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return nil, errors.New("configuration file keys must be scalars")
		}
		key := keyNode.Value
		if _, duplicate := values[key]; duplicate {
			return nil, fmt.Errorf("duplicate key in configuration file: %s", key)
		}
		value, err := scalarString(valueNode)
		if err != nil {
			return nil, fmt.Errorf("invalid value for %s in the configuration file", key)
		}
		values[key] = value
	}
	return values, nil
}

// scalarString renders a YAML scalar as the string a flag expects. A mapping, a
// sequence, an alias and null are refused: a configuration file sets flags, it
// does not carry structure or secrets.
func scalarString(node *yaml.Node) (string, error) {
	if node.Kind != yaml.ScalarNode {
		return "", errors.New("not a scalar")
	}
	var value any
	if err := node.Decode(&value); err != nil {
		return "", err
	}
	switch typed := value.(type) {
	case string:
		return typed, nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case uint64:
		return strconv.FormatUint(typed, 10), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	default:
		return "", errors.New("unsupported scalar")
	}
}
