package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// KubernetesNode is what stage scheduling cares about on a node.
type KubernetesNode struct {
	Name, OS, Arch string
	Ready          bool
}

// KubernetesPermission is one thing stages need to do in the namespace, and
// whether this identity may: "yes", "no", or "unknown".
type KubernetesPermission struct {
	Action, Allowed string
}

// KubernetesStatus is what a read-only look at the configured cluster found.
type KubernetesStatus struct {
	Context, Namespace string

	KubectlFound  bool
	ClientVersion string
	ServerVersion string
	VersionSkew   string // a warning when client and server versions are too far apart

	ContextKnown  bool
	KnownContexts []string
	Reachable     bool
	ReachError    string

	// NamespaceState is "exists", "missing", or "unknown" when this identity may not read namespaces.
	NamespaceState string
	Permissions    []KubernetesPermission
	Nodes          []KubernetesNode
	NodesNote      string // why nodes are not listed, if they are not

	Ready   bool
	Problem string // why it is not ready
	Fix     string
}

// Inspect looks at the configured cluster without changing anything: it only
// runs kubectl commands that read (version, config get-contexts, get, auth
// can-i). It creates no pod and does not touch the kubeconfig.
func (k *Kubernetes) Inspect(ctx context.Context) KubernetesStatus {
	status := KubernetesStatus{Context: k.Context, Namespace: k.Namespace, NamespaceState: "unknown"}

	// One call gives both versions, and prints the client's even when the cluster is down.
	versionJSON, versionErr := k.capture(ctx, nil, "version", "--output", "json")
	var versions struct {
		Client struct {
			GitVersion string `json:"gitVersion"`
		} `json:"clientVersion"`
		Server struct {
			GitVersion string `json:"gitVersion"`
		} `json:"serverVersion"`
	}
	_ = json.Unmarshal(versionJSON, &versions)
	status.ClientVersion, status.ServerVersion = versions.Client.GitVersion, versions.Server.GitVersion
	if executableMissing(versionErr) {
		status.Problem = "kubectl was not found"
		status.Fix = "install kubectl (https://kubernetes.io/docs/tasks/tools/) and put it on PATH"
		return status
	}
	status.KubectlFound = true
	status.VersionSkew = versionSkew(status.ClientVersion, status.ServerVersion)

	if output, err := k.capture(ctx, nil, "config", "get-contexts", "--output", "name"); err == nil {
		for _, name := range strings.Fields(string(output)) {
			status.KnownContexts = append(status.KnownContexts, name)
			if name == k.Context {
				status.ContextKnown = true
			}
		}
	}
	if !status.ContextKnown {
		status.Problem = fmt.Sprintf("kubeconfig has no context %q", k.Context)
		status.Fix = "set kubernetes.context to one of `kubectl config get-contexts`"
		return status
	}

	if versionErr != nil || status.ServerVersion == "" {
		status.ReachError = lastLine(versionErr)
		status.Problem = fmt.Sprintf("the cluster for context %q does not answer", k.Context)
		status.Fix = "start the cluster or check the context's server address and credentials"
		return status
	}
	status.Reachable = true

	switch _, err := k.capture(ctx, nil, "get", "namespace", k.Namespace, "--output", "name"); {
	case err == nil:
		status.NamespaceState = "exists"
	case strings.Contains(err.Error(), "NotFound"):
		status.NamespaceState = "missing"
	}
	var denied []string
	for _, permission := range podPermissions {
		action := permission[0] + " " + permission[1]
		if len(permission) > 2 {
			action += "/" + strings.TrimPrefix(permission[2], "--subresource=")
		}
		allowed := k.canI(ctx, permission...)
		status.Permissions = append(status.Permissions, KubernetesPermission{Action: action, Allowed: allowed})
		if allowed != "yes" {
			denied = append(denied, action)
		}
	}
	status.Nodes, status.NodesNote = k.nodes(ctx)

	switch {
	case status.NamespaceState == "missing":
		status.Problem = fmt.Sprintf("namespace %q does not exist; it is never created for you", k.Namespace)
		status.Fix = "create it yourself, for example `kubectl create namespace " + k.Namespace + "`, or set kubernetes.namespace"
	case len(denied) > 0:
		status.Problem = fmt.Sprintf("context %q may not %s in namespace %q", k.Context, strings.Join(denied, ", "), k.Namespace)
		status.Fix = "grant that identity permission to create, get and delete pods and to create pods/exec in the namespace"
	default:
		status.Ready = true
	}
	return status
}

func (k *Kubernetes) canI(ctx context.Context, permission ...string) string {
	output, _ := k.capture(ctx, nil, append([]string{"auth", "can-i"}, permission...)...)
	switch strings.TrimSpace(string(output)) {
	case "yes":
		return "yes"
	case "no":
		return "no"
	}
	return "unknown"
}

func (k *Kubernetes) nodes(ctx context.Context) ([]KubernetesNode, string) {
	output, err := k.capture(ctx, nil, "get", "nodes", "--output", "json")
	if err != nil {
		return nil, "this identity may not list nodes, so platforms cannot be checked here (" + lastLine(err) + ")"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct{ Type, Status string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(output, &list); err != nil {
		return nil, "could not read the node list: " + err.Error()
	}
	var nodes []KubernetesNode
	for _, item := range list.Items {
		node := KubernetesNode{Name: item.Metadata.Name, OS: item.Metadata.Labels["kubernetes.io/os"], Arch: item.Metadata.Labels["kubernetes.io/arch"]}
		for _, condition := range item.Status.Conditions {
			if condition.Type == "Ready" {
				node.Ready = condition.Status == "True"
			}
		}
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	return nodes, ""
}

// versionSkew warns when kubectl is more than one minor version from the
// cluster, which is outside what Kubernetes supports.
func versionSkew(client, server string) string {
	clientMinor, ok1 := minorVersion(client)
	serverMinor, ok2 := minorVersion(server)
	if !ok1 || !ok2 {
		return ""
	}
	difference := clientMinor - serverMinor
	if difference < 0 {
		difference = -difference
	}
	if difference <= 1 {
		return ""
	}
	return fmt.Sprintf("kubectl %s is %d minor versions from the cluster's %s; Kubernetes supports one. It usually works for what stages need, but use a matching kubectl if something misbehaves", client, difference, server)
}

func minorVersion(version string) (int, bool) {
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) < 2 {
		return 0, false
	}
	minor, err := strconv.Atoi(strings.TrimRight(parts[1], "+"))
	return minor, err == nil
}

func lastLine(err error) string {
	if err == nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	// kubectl's own explanation follows the exit status it wraps.
	if _, after, found := strings.Cut(line, "exit status 1: "); found {
		return after
	}
	return line
}
