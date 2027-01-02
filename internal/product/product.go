// Package product is the one place the product is named. Renaming the product
// starts here; everything that shows or stores the name is derived from these.
package product

const (
	// Name is the command name, as typed and as used in paths and image names.
	Name = "cicd"
	// DisplayName is the name people read in pages and messages.
	DisplayName = "CI/CD"
	// EnvPrefix starts every environment variable the product reads.
	EnvPrefix = "CICD_"
)

// Names that appear outside the program, derived from the ones above.
const (
	// RepoDir holds the product's files in a target repository.
	RepoDir = "." + Name
	// PipelineFile is the pipeline's path in a target repository.
	PipelineFile = RepoDir + "/pipeline.yaml"
	// ImagePrefix starts stage image names unless the control repo sets one.
	ImagePrefix = Name
	// FolderImagePrefix starts stage image names of builds without a control
	// repo. It is another one, so that cleaning those up leaves others alone.
	FolderImagePrefix = ImagePrefix + "-local"
	// DockerService is the Windows service of the engine setup installs. It has
	// its own name, pipe and data directory so it cannot collide with a "docker"
	// service or Docker Desktop.
	DockerService = Name + "-docker"
)

// Environment variables.
const (
	EnvWorkspace = EnvPrefix + "WORKSPACE"
	// EnvBuildWorkspace is the data folder of builds without a control repo.
	EnvBuildWorkspace = EnvPrefix + "BUILD_WORKSPACE"
	EnvControlRepo    = EnvPrefix + "CONTROL_REPO"
	// EnvControlRepoURL is the control repo's remote, cloned when there is no
	// checkout yet.
	EnvControlRepoURL = EnvPrefix + "CONTROL_REPO_URL"
	// EnvLocal turns local mode on or off, as --local does.
	EnvLocal     = EnvPrefix + "LOCAL"
	EnvBaseURL   = EnvPrefix + "BASE_URL"
	EnvAuthToken = EnvPrefix + "AUTH_TOKEN"
	// EnvCredentialNamespace is the only part of the environment a pipeline
	// credential store may read: every variable such a store reads starts with
	// it, however the store's prefix and references are written.
	EnvCredentialNamespace = EnvPrefix + "CRED_"
	// EnvMasterKey holds the base64 key that encrypts the built-in credential
	// store. EnvMasterKeyFile names a file holding it instead.
	EnvMasterKey            = EnvPrefix + "MASTER_KEY"
	EnvMasterKeyFile        = EnvPrefix + "MASTER_KEY_FILE"
	EnvDatabaseURL          = EnvPrefix + "DATABASE_URL"
	EnvArtifactBackend      = EnvPrefix + "ARTIFACT_BACKEND"
	EnvPackageStore         = EnvPrefix + "PACKAGE_STORE"
	EnvDockerLinuxContext   = EnvPrefix + "DOCKER_LINUX_CONTEXT"
	EnvDockerWindowsContext = EnvPrefix + "DOCKER_WINDOWS_CONTEXT"
	EnvExecutionBackend     = EnvPrefix + "EXECUTION_BACKEND"
	EnvKubernetesContext    = EnvPrefix + "KUBERNETES_CONTEXT"
	EnvKubernetesNamespace  = EnvPrefix + "KUBERNETES_NAMESPACE"
	// EnvTestKubernetesContext, when set, lets the live Kubernetes tests run
	// against that kubeconfig context, in the namespace named by
	// EnvTestKubernetesNamespace (default "default", which must already exist).
	// They create and delete pods there, so point them at a disposable cluster.
	EnvTestKubernetesContext   = EnvPrefix + "TEST_KUBERNETES_CONTEXT"
	EnvTestKubernetesNamespace = EnvPrefix + "TEST_KUBERNETES_NAMESPACE"
)

// Version and Commit identify this build of the program. A local build is
// "dev" with no commit; release builds and container images set both with
//
//	-ldflags "-X app/internal/product.Version=0.1.0 -X app/internal/product.Commit=<sha>"
//
// from the VERSION file at the repository root and the commit being built.
var (
	Version = "dev"
	Commit  = ""
)

// BuildDescription is the version and, when known, the commit, as people read
// it: "0.1.0 (commit 1a2b3c4d5e6f)".
func BuildDescription() string {
	if Commit == "" {
		return Version
	}
	short := Commit
	if len(short) > 12 {
		short = short[:12]
	}
	return Version + " (commit " + short + ")"
}
