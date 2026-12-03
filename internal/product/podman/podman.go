package podman

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const IsolationLabel = "ai-crew.isolation"

var hostConfiguration = []string{"CONTAINERS_CONF", "CONTAINERS_CONF_OVERRIDE", "CONTAINER_HOST", "CONTAINER_CONNECTION", "PODMAN_USERNS"}

func Container(ctx context.Context, args ...string) *exec.Cmd {
	return locked(ctx, isProxy, args)
}

func Build(ctx context.Context, args ...string) (*exec.Cmd, error) {
	for _, variable := range os.Environ() {
		name, value, _ := strings.Cut(variable, "=")
		if isProxy(name) && !strings.EqualFold(name, "no_proxy") && strings.Contains(value, "@") {
			return nil, fmt.Errorf("refusing to build: the host proxy variable %s carries credentials, which build steps could copy into the image; set a proxy without credentials for builds", name)
		}
	}
	return locked(ctx, func(string) bool { return false }, args), nil
}

func Isolated(verb string, args ...string) []string {
	return append([]string{verb, "--http-proxy=false", "--env-host=false", "--label", IsolationLabel + "=1"}, args...)
}

func IsIsolated(labels map[string]string) bool {
	return labels[IsolationLabel] == "1"
}

func locked(ctx context.Context, strip func(string) bool, args []string) *exec.Cmd {
	command := exec.CommandContext(ctx, "podman", append([]string{"--remote=false", "--default-mounts-file=/dev/null"}, args...)...)
	command.Env = append(slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return slices.Contains(hostConfiguration, name) || strip(name)
	}), "CONTAINERS_CONF=/dev/null")
	return command
}

func isProxy(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), "_proxy")
}
