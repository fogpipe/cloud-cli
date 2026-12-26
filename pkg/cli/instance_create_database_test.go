package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstanceCreateNamesItsFirstDatabase(t *testing.T) {
	const project = "2a11900f-4773-47ce-8b6e-7182e628fdbf"
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances") {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"db1","name":"orders-main","database":"orders","status":"provisioning"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("FPCLOUD_API_URL", srv.URL)
	t.Setenv("FPCLOUD_API_KEY", "test-key")

	rootCmd.SetArgs([]string{"instance", "create", "orders-main", "--database", "orders", "--project", project, "-o", "json"})
	defer func() {
		rootCmd.SetArgs(nil)
		for name, value := range map[string]string{"output": "table", "project": ""} {
			f := rootCmd.PersistentFlags().Lookup(name)
			_ = f.Value.Set(value)
			f.Changed = false
		}
		_ = dbCreateCmd.Flags().Set("database", "")
	}()
	var err error
	out := captureStdout(t, func() { err = rootCmd.Execute() })
	require.NoError(t, err)
	assert.Equal(t, "orders", sent["database"])
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), "stdout was:\n%s", out)
	assert.Equal(t, "orders", got["database"])
}
