package bitbucketdatacenter

import (
	"fmt"
	"net/http"
	"testing"

	bbtest "github.com/openshift-pipelines/pipelines-as-code/pkg/provider/bitbucketdatacenter/test"
	"go.uber.org/zap"
	"gotest.tools/v3/assert"
	rtesting "knative.dev/pkg/reconciler/testing"
)

func TestGetTektonDirMissingDirectory(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		wantErrMsg string
	}{
		{
			name:   "missing .tekton directory is not an error",
			status: http.StatusNotFound,
		},
		{
			name:       "genuine listing failure is still an error",
			status:     http.StatusInternalServerError,
			wantErrMsg: "cannot list content of .tekton directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			event := bbtest.MakeEvent(nil)
			client, mux, tearDown, tURL := bbtest.SetupBBDataCenterClient(t)
			defer tearDown()
			v := &Provider{Logger: zap.NewNop().Sugar(), baseURL: tURL, client: client, projectKey: event.Organization}
			mux.HandleFunc(fmt.Sprintf("/projects/%s/repos/%s/files/.tekton", event.Organization, event.Repository),
				func(rw http.ResponseWriter, _ *http.Request) {
					rw.WriteHeader(tt.status)
				})

			content, err := v.GetTektonDir(ctx, event, ".tekton", "")
			if tt.wantErrMsg != "" {
				assert.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, "", content)
		})
	}
}
