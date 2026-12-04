package cmd

import (
	"testing"

	"github.com/alireza0/s-ui/service"
)

// The CLI never initialises the logger, so a password check that logged from
// inside the service panicked on a nil logger: `s-ui admin -reset -yes` sets
// "admin", which is weak, and took the process down.
func TestAdminCommandsWithWeakPasswordsDoNotPanic(t *testing.T) {
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	resetAdmin(true)
	updateAdmin("someone", "weak")
	user, err := (&service.UserService{}).GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if user.Username != "someone" {
		t.Fatalf("username = %q, want %q", user.Username, "someone")
	}
}

// Without a terminal there is nowhere to read a password without echoing it,
// so the interactive reset must refuse instead of reading a visible line.
func TestReadNewPasswordRefusesWithoutATerminal(t *testing.T) {
	if _, err := readNewPassword(); err == nil {
		t.Fatal("read a password without a terminal")
	}
}
