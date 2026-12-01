// Package env provides a single place to define environment variables that are
// exported to child processes (Bash tool, hooks, MCP servers, etc.).
//
// Cube variables are also emitted with the legacy SAN_ and Claude-compatible
// CLAUDE_ prefixes.
package setting

import (
	"os"
)

const (
	prefix       = "CUBE_"
	legacyPrefix = "SAN_"
	aliasPrefix  = "CLAUDE_"
)

var aliasPrefixes = []string{legacyPrefix, aliasPrefix}

// EnvPair creates env entries for a single key=value, including aliases.
//
//	EnvPair("PROJECT_DIR", "/tmp") →
//	  ["CUBE_PROJECT_DIR=/tmp", "SAN_PROJECT_DIR=/tmp", "CLAUDE_PROJECT_DIR=/tmp"]
func EnvPair(key, value string) []string {
	out := make([]string, 0, 1+len(aliasPrefixes))
	out = append(out, prefix+key+"="+value)
	for _, a := range aliasPrefixes {
		out = append(out, a+key+"="+value)
	}
	return out
}

// EnvPairs creates env entries for multiple key=value pairs.
func EnvPairs(kvs ...string) []string {
	if len(kvs)%2 != 0 {
		panic("config.EnvPairs: odd number of arguments")
	}
	out := make([]string, 0, len(kvs)/2*(1+len(aliasPrefixes)))
	for i := 0; i < len(kvs); i += 2 {
		out = append(out, EnvPair(kvs[i], kvs[i+1])...)
	}
	return out
}

// Getenv prefers CUBE_, then SAN_, then CLAUDE_. An explicit empty value
// suppresses fallback.
func Getenv(suffix string) string {
	if v, ok := os.LookupEnv(prefix + suffix); ok {
		return v
	}
	if v, ok := os.LookupEnv(legacyPrefix + suffix); ok {
		return v
	}
	return os.Getenv(aliasPrefix + suffix)
}
