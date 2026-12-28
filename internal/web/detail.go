package web

import (
	"context"

	"app/internal/build"
	"app/internal/packagestore"
)

// buildDetail is everything a page shows about one build.
type buildDetail struct {
	Run       build.Run        `json:"run"`
	Stages    []build.StageRun `json:"stages"`
	CommitURL string           `json:"commit_url"`
	// LinkError says why commit links are missing, if configuration is why.
	LinkError string `json:"link_error,omitempty"`
	// Inbox is what the build consumed and Outbox what it published.
	Inbox  []packageUse `json:"inbox"`
	Outbox []packageUse `json:"outbox"`
	// Promotions are those this build could be released with; whether it is
	// eligible is checked when one is asked for. PromotionError says why they
	// are unknown.
	Promotions     []string `json:"promotions,omitempty"`
	PromotionError string   `json:"promotion_error,omitempty"`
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

func (h Handler) buildDetail(ctx context.Context, run build.Run, repositoryURL string) (buildDetail, error) {
	detail := buildDetail{Run: run, Stages: []build.StageRun{}, Inbox: []packageUse{}, Outbox: []packageUse{}}
	stages, err := h.Store.Stages(ctx, run.ID)
	if err != nil {
		return buildDetail{}, err
	}
	if len(stages) > 0 {
		detail.Stages = stages
	}
	detail.LinkError = h.linkError()
	if h.Promotions != nil && repositoryURL != "" && run.Status == "succeeded" && run.Promotion == "" {
		if detail.Promotions, err = h.Promotions.PromotionNames(); err != nil {
			detail.PromotionError = err.Error()
		}
	}
	if repositoryURL != "" {
		detail.CommitURL = h.commitURL(repositoryURL, run.Commit)
	}
	records, err := h.Store.RunPackages(ctx, run.ID)
	if err != nil {
		return buildDetail{}, err
	}
	for _, record := range records {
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
