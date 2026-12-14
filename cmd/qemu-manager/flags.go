package main

import (
	"fmt"
	"strconv"
	"strings"

	"qemu-manager/internal/config"
)

// splitCustomFlags removes CLI-only flags (--vm, --utm, --json, ...) from args
// and passes everything else, including config flags, to config.Load.
//
// The maps include the leading dashes. String flags support "--name value" and
// "--name=value"; bool flags support "--name" and "--name=true|false".
func splitCustomFlags(args []string, stringsDst map[string]*string, boolsDst map[string]*bool) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name, value, hasValue := strings.Cut(arg, "=")
		if dst, ok := stringsDst[name]; ok {
			if !hasValue {
				i++
				if i >= len(args) {
					return nil, fmt.Errorf("flag %s 缺少取值", name)
				}
				value = args[i]
			}
			*dst = value
			continue
		}
		if dst, ok := boolsDst[name]; ok {
			if !hasValue {
				*dst = true
				continue
			}
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return nil, fmt.Errorf("flag %s 需要 true/false，收到 %q", name, value)
			}
			*dst = parsed
			continue
		}
		rest = append(rest, arg)
	}
	return rest, nil
}

func hasHelpFlag(args []string) bool {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

// loadConfig accepts the shared config flags plus --manager-port, which is
// translated to --listen 127.0.0.1:<port>. Config.Validate then applies the
// usual loopback/reserved-port checks.
func loadConfig(args []string) (config.Config, error) {
	var managerPort string
	rest, err := splitCustomFlags(args, map[string]*string{"--manager-port": &managerPort}, nil)
	if err != nil {
		return config.Config{}, err
	}
	if managerPort != "" {
		for _, arg := range rest {
			if arg == "--addr" || arg == "-addr" ||
				strings.HasPrefix(arg, "--addr=") || strings.HasPrefix(arg, "-addr=") ||
				arg == "--listen" || arg == "-listen" ||
				strings.HasPrefix(arg, "--listen=") || strings.HasPrefix(arg, "-listen=") {
				return config.Config{}, fmt.Errorf("--manager-port 与 --addr/--listen 不能同时使用")
			}
		}
		port, err := strconv.Atoi(managerPort)
		if err != nil || port < 1 || port > 65535 {
			return config.Config{}, fmt.Errorf("--manager-port 必须是 1-65535，收到 %q", managerPort)
		}
		rest = append(rest, "--listen", fmt.Sprintf("127.0.0.1:%d", port))
	}
	return config.Load(rest)
}
