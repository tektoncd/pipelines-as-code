package bitbucketcloud

import (
	"net/http"
	"testing"

	bbcloudtest "github.com/openshift-pipelines/pipelines-as-code/pkg/provider/bitbucketcloud/test"
	"go.uber.org/zap"
	"gotest.tools/v3/assert"
	rtesting "knative.dev/pkg/reconciler/testing"
)

func TestGetTektonDirMissingDirectory(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantErrMsg string
	}{
		{
			name:   "missing .tekton directory is not an error",
			status: http.StatusNotFound,
			body:   `{"type": "error", "error": {"message": "No such file or directory"}}`,
		},
		{
			name:       "genuine listing failure is still an error",
			status:     http.StatusInternalServerError,
			body:       `{"type": "error", "error": {"message": "internal"}}`,
			wantErrMsg: "500 Internal Server Error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := rtesting.SetupFakeContext(t)
			bbclient, mux, tearDown := bbcloudtest.SetupBBCloudClient(t)
			defer tearDown()
			event := bbcloudtest.MakeEvent(nil)
			v := &Provider{Logger: zap.NewNop().Sugar(), bbClient: bbclient}
			mux.HandleFunc("/repositories/"+event.Organization+"/"+event.Repository+"/src/"+event.SHA+"/.tekton",
				func(rw http.ResponseWriter, _ *http.Request) {
					rw.WriteHeader(tt.status)
					_, _ = rw.Write([]byte(tt.body))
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
