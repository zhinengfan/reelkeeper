package setup

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func TestViewExcludesSensitiveInputs(t *testing.T) {
	base := emptyConfig(t)
	t.Setenv("RK_TEST_SECRET", "secret-sample")
	base.Files[rules.SourcesFile] = []byte(`cms:
  - key: legacy
    api: "https://example.invalid/list?secret=secret-sample"
indexers:
  - id: first
    url: "https://example.invalid"
    driver: torznab
    apikey_env: RK_TEST_SECRET
fntv:
  credential_ref: "secret-sample"
  base: "https://secret-sample@example.invalid"
`)
	v, err := (DownloadOverrides{}).ReadView(base)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil || strings.Contains(string(raw), "secret-sample") || strings.Contains(string(raw), "RK_TEST_SECRET") || len(v.Draft.CMS) > 0 || len(v.Managed) == 0 {
		t.Fatal("view exposed connection credentials or missed a deployment override")
	}
}
