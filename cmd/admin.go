package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"golang.org/x/term"
)

// confirm asks before an irreversible change. It returns false when there is no
// terminal to ask on, so a script that reaches this by accident stops rather
// than proceeding unattended.
func confirm(prompt string) bool {
	fmt.Print(prompt)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Println()
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

// resetAdmin resets the first admin account to the username "admin".
//
// Interactively it confirms, then asks for the new password twice without
// echoing it. -yes skips all of that and resets to admin/admin, the historical
// scripted behaviour, so a script that needs the default still gets it.
func resetAdmin(assumeYes bool) {
	newPassword := "admin"

	if !assumeYes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Println(errNoTerminal)
			return
		}
		fmt.Println("This resets the first admin account to the username \"admin\" with a new password.")
		if !confirm("Type y to continue: ") {
			fmt.Println("cancelled")
			return
		}
		password, err := readNewPassword()
		if err != nil {
			fmt.Println(err)
			return
		}
		newPassword = password
	}

	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	userService := service.UserService{}
	err = userService.UpdateFirstUser("admin", newPassword)
	if err != nil {
		fmt.Println("reset admin credentials failed:", err)
		return
	}

	if assumeYes {
		fmt.Println("reset admin credentials success")
		fmt.Println("Change them now: s-ui admin -username <user> -password <pass>")
		return
	}
	fmt.Println("reset admin credentials success: username \"admin\" with the new password")
	warnWeakPassword(newPassword)
}

var errNoTerminal = errors.New("no terminal to read the new password from: run this in a terminal, or use -username and -password")

// readNewPassword asks for a password twice on the terminal without echoing
// it. With no terminal it refuses rather than read a visible line: a password
// typed where it shows up on screen or in a log is not worth having.
func readNewPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errNoTerminal
	}
	fmt.Print("Enter new password: ")
	first, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("error reading password: %w", err)
	}
	if len(first) == 0 {
		return "", errors.New("password cannot be empty")
	}
	fmt.Print("Confirm new password: ")
	second, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("error reading password: %w", err)
	}
	// Taken as typed: leading and trailing spaces are part of a password.
	if string(first) != string(second) {
		return "", errors.New("passwords do not match")
	}
	return string(first), nil
}

// warnWeakPassword prints, rather than logs, the strength warning: the CLI
// never initialises the logger.
func warnWeakPassword(password string) {
	if warning := service.PasswordStrengthWarning(password); warning != "" {
		fmt.Println("warning:", warning)
	}
}

func updateAdmin(username string, password string) {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	if username != "" || password != "" {
		userService := service.UserService{}
		err := userService.UpdateFirstUser(username, password)
		if err != nil {
			fmt.Println("reset admin credentials failed:", err)
		} else {
			fmt.Println("reset admin credentials success")
			if password != "" {
				warnWeakPassword(password)
			}
		}
	}
}

func showAdmin() {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}
	userService := service.UserService{}
	userModel, err := userService.GetFirstUser()
	if err != nil {
		fmt.Println("get current user info failed,error info:", err)
	}
	username := userModel.Username
	userpasswd := userModel.Password
	if (username == "") || (userpasswd == "") {
		fmt.Println("current username or password is empty")
	}
	fmt.Println("First admin credentials:")
	fmt.Println("\tUsername:\t", username)
	fmt.Println("\tPassword:\t <hashed, not recoverable>")
	fmt.Println("To set a new password, run: s-ui admin -username <user> -password <pass>")
}
