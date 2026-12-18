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
)

// Environment variables.
const (
	EnvWorkspace            = EnvPrefix + "WORKSPACE"
	EnvControlRepo          = EnvPrefix + "CONTROL_REPO"
	EnvBaseURL              = EnvPrefix + "BASE_URL"
	EnvAuthToken            = EnvPrefix + "AUTH_TOKEN"
	EnvWebhookSecret        = EnvPrefix + "WEBHOOK_SECRET"
	EnvDatabaseURL          = EnvPrefix + "DATABASE_URL"
	EnvArtifactBackend      = EnvPrefix + "ARTIFACT_BACKEND"
	EnvPackageStore         = EnvPrefix + "PACKAGE_STORE"
	EnvDockerLinuxContext   = EnvPrefix + "DOCKER_LINUX_CONTEXT"
	EnvDockerWindowsContext = EnvPrefix + "DOCKER_WINDOWS_CONTEXT"
	EnvExecutionBackend     = EnvPrefix + "EXECUTION_BACKEND"
)
