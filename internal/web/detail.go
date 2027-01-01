package web

import (
	"context"
	"slices"
	"strings"

	"app/internal/build"
	"app/internal/packagestore"
)

// buildDetail is everything a page shows about one build.
type buildDetail struct {
	Run       build.Run        `json:"run"`
	Stages    []build.StageRun `json:"stages"`
	CommitURL string           `json:"commit_url"`
	// CommitMessage is the first line of the commit's message, or "" when this
	// server has no copy of the commit. CommitMessageError says why it could
	// not be read.
	CommitMessage      string `json:"commit_message,omitempty"`
	CommitMessageError string `json:"commit_message_error,omitempty"`
	// LinkError says why commit links are missing, if configuration is why.
	LinkError string `json:"link_error,omitempty"`
	// Inbox is what the build consumed and Outbox what it published.
	Inbox  []packageUse `json:"inbox"`
	Outbox []packageUse `json:"outbox"`
	// Unpublished are the packages its pipeline declares that are not in Outbox:
	// those still to come while it runs, or that it ended without.
	Unpublished []unpublishedPackage `json:"unpublished"`
	// ReleaseTags are the tags that release this build once they are pushed to
	// its commit. ReleaseTagError says why they are unknown.
	ReleaseTags     []releaseTag `json:"release_tags,omitempty"`
	ReleaseTagError string       `json:"release_tag_error,omitempty"`
}

type releaseTag struct {
	Promotion string `json:"promotion"`
	Tag       string `json:"tag"`
}

type unpublishedPackage struct {
	Name    string `json:"name"`
	Profile string `json:"profile"`
}

// packageUse is a package a build consumed or published.
type packageUse struct {
	Name string `json:"name"`
	// Alias is the pipeline's name for a consumed package.
	Alias string `json:"alias,omitempty"`
	// Selector is the version asked for, or the label a publish moved.
	Selector string `json:"selector"`
	Digest   string `json:"digest"`
	// Version identifies the published package in the store.
	Version string `json:"version"`
	// Profile is the signing profile the package was made with.
	Profile        string `json:"profile"`
	Commit         string `json:"commit"`
	CommitURL      string `json:"commit_url"`
	ProducerRunID  string `json:"producer_run_id"`
	ProducerExists bool   `json:"producer_exists"`
}

// commitMessage returns a commit's message for a page, or why it is missing if
// something is wrong. A build is shown either way.
func (h Handler) commitMessage(ctx context.Context, repositoryURL, commit string) (message, problem string) {
	if h.Git == nil || repositoryURL == "" {
		return "", ""
	}
	message, _, err := h.Git.CommitMessage(ctx, repositoryURL, commit)
	if err != nil {
		return "", err.Error()
	}
	return message, ""
}

func (h Handler) buildDetail(ctx context.Context, run build.Run, repositoryURL string) (buildDetail, error) {
	detail := buildDetail{Run: run, Stages: []build.StageRun{}, Inbox: []packageUse{}, Outbox: []packageUse{},
		Unpublished: []unpublishedPackage{}}
	stages, err := h.Store.Stages(ctx, run.ID)
	if err != nil {
		return buildDetail{}, err
	}
	if len(stages) > 0 {
		detail.Stages = stages
		if h.HideInfrastructure {
			detail.Stages = slices.Clone(stages)
			for i := range detail.Stages {
				detail.Stages[i].Host = nil
			}
		}
	}
	detail.LinkError = h.linkError()
	if h.ReleaseTags != nil && repositoryURL != "" && run.Status == "succeeded" && run.Promotion == "" && run.Version != "" {
		patterns, err := h.ReleaseTags.ReleaseTags(repositoryURL)
		if err != nil {
			detail.ReleaseTagError = err.Error()
		}
		for promotion, pattern := range patterns {
			detail.ReleaseTags = append(detail.ReleaseTags, releaseTag{Promotion: promotion, Tag: pattern.Tag(run.Version)})
		}
		slices.SortFunc(detail.ReleaseTags, func(a, b releaseTag) int { return strings.Compare(a.Promotion, b.Promotion) })
	}
	if repositoryURL != "" {
		detail.CommitURL = h.commitURL(repositoryURL, run.Commit)
	}
	records, err := h.Store.RunPackages(ctx, run.ID)
	if err != nil {
		return buildDetail{}, err
	}
	if run.Inputs == nil && run.EffectiveIdentity != "" {
		detail.Run.Inputs = build.RecoverInputs(run, records)
	}
	for _, record := range build.UnpublishedPackages(records) {
		detail.Unpublished = append(detail.Unpublished, unpublishedPackage{Name: record.Package, Profile: record.Profile})
	}
	for _, record := range records {
		if record.Role == build.PackageDeclared {
			continue
		}
		use := packageUse{
			Name: record.Package, Alias: record.Alias, Selector: record.Selector, Digest: record.Digest,
			Version: packagestore.EntryName(record.Commit, record.Digest, record.Profile),
			Profile: record.Profile,
			Commit:  record.Commit, ProducerRunID: record.ProducerRunID,
		}
		use.CommitURL = h.commitURL(record.Repository, record.Commit)
		// An empty ID would list every run.
		if record.ProducerRunID != "" {
			producer, err := h.Store.Runs(ctx, record.ProducerRunID)
			if err != nil {
				return buildDetail{}, err
			}
			use.ProducerExists = len(producer) > 0
		}
		if record.Role == build.PackageConsumed {
			detail.Inbox = append(detail.Inbox, use)
		} else {
			detail.Outbox = append(detail.Outbox, use)
		}
	}
	return detail, nil
}
