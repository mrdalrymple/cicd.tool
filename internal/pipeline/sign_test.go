package pipeline

import (
	"slices"
	"strings"
	"testing"
)

const signPipeline = `stages:
  installer:
    container: {dockerfile: Dockerfile}
    inbox: {binaries: a-signed}
    steps: [pack]
  a-signed:
    sign: {certificate: release, from: build, files: ["*.exe"]}
  build:
    container: {dockerfile: Dockerfile}
    steps: [compile]
    outbox: [app.exe]
`

func TestSigningStageRunsBetweenItsNeighbours(t *testing.T) {
	spec, order, err := Load(strings.NewReader(signPipeline))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"build", "a-signed", "installer"}) {
		t.Errorf("order = %v", order)
	}
	if sign := spec.Stages["a-signed"].Sign; sign == nil || sign.Certificate != "release" || sign.From != "build" || sign.Files[0] != "*.exe" {
		t.Errorf("sign = %+v", sign)
	}
}

func TestSigningStageRejectsWhatItCannotMean(t *testing.T) {
	sign := `sign: {certificate: release, from: build, files: ["*.exe"]}`
	for replacement, want := range map[string]string{
		sign + "\n    steps: [x]":                                            "cannot also set",
		sign + "\n    credentials: [a/b]":                                    "cannot also set",
		`sign: {certificate: release, from: nowhere, files: ["*.exe"]}`:      `unknown stage "nowhere"`,
		`sign: {certificate: release, from: dependency.x, files: ["*.exe"]}`: "unknown stage",
		`sign: {certificate: release, from: a-signed, files: ["*.exe"]}`:     "cycle",
		`sign: {from: build, files: ["*.exe"]}`:                              "sign.certificate",
		`sign: {certificate: release, from: build}`:                          "at least one file",
		`sign: {certificate: release, from: build, files: ["../x"]}`:         "escape",
		`sign: {certificate: release, from: build, files: ["[x"]}`:           "pattern",
		`sign: {signer: windows, from: build, files: ["*.exe"]}`:             "signer",
	} {
		_, _, err := Load(strings.NewReader(strings.Replace(signPipeline, sign, replacement, 1)))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", replacement, err, want)
		}
	}
}
