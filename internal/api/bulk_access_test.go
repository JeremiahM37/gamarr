package api

import (
	"net/http"
	"testing"
)

func TestBulkJobActionsAreAdminOnly(t *testing.T) {
	env := newTestEnv(t, nil)
	_, admin := env.addUser("root", "admin")
	_, user := env.addUser("bob", "user")
	env.jobs.Set("job", map[string]interface{}{"title": "Game", "status": "downloading"})

	for _, path := range []string{"/api/admin/bulk/retry", "/api/admin/bulk/cancel"} {
		wantStatus(t, env.do("POST", path, "", withSession(user)), http.StatusForbidden)
	}
	if !env.jobs.Contains("job") {
		t.Fatal("a refused cancel removed the job")
	}

	wantStatus(t, env.do("POST", "/api/admin/bulk/cancel", "", withSession(admin)), http.StatusOK)
	if env.jobs.Contains("job") {
		t.Fatal("an admin's cancel left the job")
	}
}
