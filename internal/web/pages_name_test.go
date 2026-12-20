package web

import (
	"strings"
	"testing"
)

func TestServedAssetsHaveNoNamePlaceholders(t *testing.T) {
	assets := map[string]string{
		"index":       indexPage,
		"repository":  repositoryPage,
		"API docs":    apiDocsPage,
		"OpenAPI":     string(openAPISpec),
		"build page":  runPage,
		"packages":    packagesPage,
		"credentials": credentialsPage,
		"script":      sharedScript,
		"styles":      sharedStyle,
	}
	for name, asset := range assets {
		if strings.Contains(asset, "__PRODUCT__") || strings.Contains(asset, "__COMMAND__") {
			t.Errorf("%s still has a product name placeholder", name)
		}
	}
}
