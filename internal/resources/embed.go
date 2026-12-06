// Package resources embeds the plugin's management UI pages.
package resources

import _ "embed"

//go:embed quota_page.html
var QuotaPage string

//go:embed prediction_page.html
var PredictionPage string
