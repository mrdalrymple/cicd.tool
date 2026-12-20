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
	// DockerContext is the context that setup creates for the Linux engine.
	DockerContext = Name + "-linux"
	// DockerWindowsContext is the context that setup creates for the Windows
	// engine it installs itself, when Docker Desktop is not used.
	DockerWindowsContext = Name + "-windows"
	// DockerService is the Windows service of the engine setup installs. It has
	// its own name, pipe and data directory so it cannot collide with a "docker"
	// service or Docker Desktop.
	DockerService = Name + "-docker"
)

// Environment variables.
const (
	EnvWorkspace   = EnvPrefix + "WORKSPACE"
	EnvControlRepo = EnvPrefix + "CONTROL_REPO"
	EnvBaseURL     = EnvPrefix + "BASE_URL"
	EnvAuthToken   = EnvPrefix + "AUTH_TOKEN"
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
	// EnvTestKubernetesContext, when set, lets the live Kubernetes tests run
	// against that kubeconfig context, in the namespace named by
	// EnvTestKubernetesNamespace (default "default", which must already exist).
	// They create and delete pods there, so point them at a disposable cluster.
	EnvTestKubernetesContext   = EnvPrefix + "TEST_KUBERNETES_CONTEXT"
	EnvTestKubernetesNamespace = EnvPrefix + "TEST_KUBERNETES_NAMESPACE"
)
