package github

// Host and the templates describe GitHub's pages of commits and files.
const (
	Host              = "github.com"
	CommitURLTemplate = "https://github.com/{path}/commit/{sha}"
	FileURLTemplate   = "https://github.com/{path}/blob/{sha}/{file}#L{line}"
)
