package service

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

type UserService struct {
}

func (s *UserService) GetFirstUser() (*model.User, error) {
	db := database.GetDB()

	user := &model.User{}
	err := db.Model(model.User{}).
		First(user).
		Error
	if err != nil {
		return nil, err
	}
	return user, nil
}

// PasswordStrengthWarning describes why a freshly set password is obviously
// weak, or returns "" for one that is not. It only advises: callers warn and
// carry on. It returns the text instead of logging it because the CLI, which
// sets passwords too, never initialises the logger.
func PasswordStrengthWarning(password string) string {
	if len(password) < 8 {
		return "password is shorter than 8 characters, consider using a stronger password"
	}
	var hasUpper, hasLower, hasDigit bool
	for _, c := range password {
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	if !hasUpper || !hasLower || !hasDigit {
		return "password lacks complexity (recommend using uppercase, lowercase, and digits)"
	}
	return ""
}

func (s *UserService) UpdateFirstUser(username string, password string) error {
	if username == "" {
		return common.NewError("username can not be empty")
	} else if password == "" {
		return common.NewError("password can not be empty")
	}
	hashedPass, err := util.HashPassword(password)
	if err != nil {
		return err
	}
	db := database.GetDB()
	user := &model.User{}
	err = db.Model(model.User{}).First(user).Error
	if database.IsNotFound(err) {
		user.Username = username
		user.Password = hashedPass
		return db.Model(model.User{}).Create(user).Error
	} else if err != nil {
		return err
	}
	oldUsername := user.Username
	user.Username = username
	user.Password = hashedPass
	return saveCredentials(user, oldUsername)
}

// saveCredentials writes the changed credentials of user and, in the same
// transaction, removes all sessions of the account. They are stored under
// oldUsername, the name it had until now. A session obtained with the old
// credentials must not outlast them.
//
// It also removes the sessions of users that do not exist. After a restore the
// panel's live sessions stand next to the users of the uploaded database, and
// one whose account is not among them would otherwise never be ended.
func saveCredentials(user *model.User, oldUsername string) error {
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(user).Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM sessions WHERE username = ? OR username NOT IN (SELECT username FROM users)", oldUsername).Error
	})
}

// maxSessionLifetime is the longest a session may last, and what it gets when
// sessionMaxAge is 0. With 0 the browser keeps the cookie until it is closed,
// but securecookie stops accepting the signature after 30 days (its default)
// regardless of the setting, so the session does not last longer either.
const maxSessionLifetime = 30 * 24 * time.Hour

// NewSession stores a session for a login of username and returns its token,
// the value the cookie is to hold. maxAge is the sessionMaxAge setting, in
// minutes.
func (s *UserService) NewSession(username string, maxAge int) (string, error) {
	db := database.GetDB()
	now := time.Now()
	// Expired sessions are cleared out here, and only here.
	err := db.Where("expiry <= ?", now.Unix()).Delete(&model.Session{}).Error
	if err != nil {
		return "", err
	}
	lifetime := maxSessionLifetime
	if maxAge > 0 && time.Duration(maxAge) < lifetime/time.Minute {
		lifetime = time.Duration(maxAge) * time.Minute
	}
	session := &model.Session{
		Token:    common.Random(32),
		Username: username,
		Expiry:   now.Add(lifetime).Unix(),
	}
	err = db.Create(session).Error
	if err != nil {
		return "", err
	}
	return session.Token, nil
}

// SessionUser returns the username of the session token belongs to. It returns
// "" when no session answers to the token: none was ever issued, it ran out, or
// it was ended by a logout or a change of credentials. An error means only that
// the lookup did not work; the session may well be alive.
func (s *UserService) SessionUser(token string) (string, error) {
	if token == "" {
		return "", nil
	}
	var username string
	err := database.GetDB().Model(model.Session{}).
		Where("token = ? AND expiry > ?", token, time.Now().Unix()).
		Select("username").Scan(&username).Error
	return username, err
}

// EndSession removes the session token belongs to. Having none is no error.
func (s *UserService) EndSession(token string) error {
	return database.GetDB().Where("token = ?", token).Delete(&model.Session{}).Error
}

func (s *UserService) Login(username string, password string, remoteIP string) (string, error) {
	// This already charges the attempt to the address, ahead of the password
	// comparison and not behind it; BeginLoginAttempt explains why.
	locked, remaining, tripped := BeginLoginAttempt(remoteIP)
	if locked {
		logger.Warning("login refused, too many failures from ", remoteIP)
		return "", common.NewErrorf("too many failed attempts, try again in %d minute(s)",
			int(remaining.Minutes())+1)
	}

	user := s.CheckUser(username, password, remoteIP)
	if user == nil {
		if tripped {
			logger.Warning("login locked out for ", remoteIP, " after ", maxLoginFailures, " failed attempts")
		}
		// The message stays the same whether the user exists or not.
		return "", common.NewError("wrong user or password! IP: ", remoteIP)
	}

	NoteLoginSuccess(remoteIP)
	return user.Username, nil
}

func (s *UserService) CheckUser(username string, password string, remoteIP string) *model.User {
	db := database.GetDB()

	user := &model.User{}
	err := db.Model(model.User{}).
		Where("username = ?", username).
		First(user).
		Error
	if database.IsNotFound(err) {
		// Same work as a real check, so an unknown username cannot be told
		// apart from a known one by how long the answer takes.
		util.BurnPasswordCheck(password)
		return nil
	} else if err != nil {
		logger.Warning("check user err:", err, " IP: ", remoteIP)
		return nil
	}

	if !util.CheckPassword(password, user.Password) {
		return nil
	}

	if !util.IsHashedPassword(user.Password) {
		if hashedPass, err := util.HashPassword(password); err == nil {
			// The upgrade replaces the value this login was checked against
			// and no other: hashing is slow, the password may have been
			// changed in the meantime, and the old one must not come back.
			if err := db.Model(model.User{}).Where("id = ? AND password = ?", user.Id, user.Password).Update("password", hashedPass).Error; err != nil {
				logger.Warning("unable to upgrade stored password", err)
			} else {
				user.Password = hashedPass
			}
		}
	}

	lastLoginTxt := time.Now().Format("2006-01-02 15:04:05") + " " + remoteIP
	err = db.Model(model.User{}).
		Where("username = ?", username).
		Update("last_logins", &lastLoginTxt).Error
	if err != nil {
		logger.Warning("unable to log login data", err)
	}
	return user
}

func (s *UserService) GetUsers() (*[]model.User, error) {
	var users []model.User
	db := database.GetDB()
	err := db.Model(model.User{}).Select("id,username,last_logins").Scan(&users).Error
	if err != nil {
		return nil, err
	}
	return &users, nil
}

// changePassMu serialises ChangePass: every call checks the old password
// against what the call before it stored, not against a row read earlier.
var changePassMu sync.Mutex

// ChangePass rewrites the credentials of the logged-in user.
//
// It takes the username from the session rather than an id from the form. The
// id used to come straight from the request, so any authenticated user could
// rewrite the credentials of any other account by posting a different number,
// and with a single-admin panel that means taking the panel over.
func (s *UserService) ChangePass(loginUser string, oldPass string, newUser string, newPass string) error {
	if loginUser == "" {
		return common.NewError("not logged in")
	}
	if newUser == "" {
		return common.NewError("username can not be empty")
	}
	if newPass == "" {
		// Left unchecked, this stored a bcrypt hash of "" and the panel
		// authenticated anyone who submitted an empty password.
		return common.NewError("password can not be empty")
	}

	// Reading the row and writing it are two bcrypt operations apart. Without
	// the lock, a request that had read the row before another change was
	// stored still saw the old password as correct, and went on to write its
	// own credentials over the ones just saved.
	changePassMu.Lock()
	defer changePassMu.Unlock()

	db := database.GetDB()
	user := &model.User{}
	err := db.Model(model.User{}).Where("username = ?", loginUser).First(user).Error
	if err != nil {
		return err
	}
	if !util.CheckPassword(oldPass, user.Password) {
		return common.NewError("wrong password")
	}
	hashedPass, err := util.HashPassword(newPass)
	if err != nil {
		return err
	}
	if warning := PasswordStrengthWarning(newPass); warning != "" {
		logger.Warning("Weak password for user '", loginUser, "': ", warning)
	}
	// The CLI sets the credentials from another process, where the lock means
	// nothing. The write is therefore also bound to the stored password that
	// was checked, and it changes these two columns and no others.
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		res := tx.Model(model.User{}).
			Where("id = ? AND password = ?", user.Id, user.Password).
			Updates(map[string]interface{}{"username": newUser, "password": hashedPass})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return common.NewError("the credentials were changed meanwhile, please try again")
		}
		return tx.Exec("DELETE FROM sessions WHERE username = ? OR username NOT IN (SELECT username FROM users)", loginUser).Error
	})
}

func (s *UserService) LoadTokens() ([]byte, error) {
	db := database.GetDB()
	var tokens []model.Tokens
	err := db.Model(model.Tokens{}).Preload("User").Where("expiry == 0 or expiry > ?", time.Now().Unix()).Find(&tokens).Error
	if err != nil {
		return nil, err
	}
	var result []map[string]interface{}
	for _, t := range tokens {
		if t.User == nil {
			// user_id points at no row in users. Nothing enforces that foreign
			// key, and a restored backup may bring such a row along. A token
			// without an owner is left out of the list. Reading its username
			// used to panic, which killed the panel on start and left the
			// list unchanged after every reload.
			logger.Warningf("ignoring API token %d: its user does not exist", t.Id)
			continue
		}
		result = append(result, map[string]interface{}{
			"token":    t.Token,
			"expiry":   t.Expiry,
			"username": t.User.Username,
		})
	}
	jsonResult, _ := json.MarshalIndent(result, "", "  ")
	return jsonResult, nil
}

func (s *UserService) GetUserTokens(username string) (*[]model.Tokens, error) {
	db := database.GetDB()
	var token []model.Tokens
	err := db.Model(model.Tokens{}).Select("id,desc,'****' as token,expiry,user_id").Where("user_id = (select id from users where username = ?)", username).Find(&token).Error
	if err != nil && !database.IsNotFound(err) {
		println(err.Error())
		return nil, err
	}
	return &token, nil
}

func (s *UserService) AddToken(username string, expiry int64, desc string) (string, error) {
	db := database.GetDB()
	var userId uint
	err := db.Model(model.User{}).Where("username = ?", username).Select("id").Scan(&userId).Error
	if err != nil {
		return "", err
	}
	if userId == 0 {
		// Scan is silent when no row matches. A session still carries the
		// username it logged in with, so once the account is renamed the
		// lookup finds nobody and the token used to be saved with user_id 0.
		return "", common.NewError("user not found, please log in again")
	}
	if expiry > 0 {
		expiry = expiry*86400 + time.Now().Unix()
	}
	token := &model.Tokens{
		Token:  common.Random(32),
		Desc:   desc,
		Expiry: expiry,
		UserId: userId,
	}
	err = db.Create(token).Error
	if err != nil {
		return "", err
	}
	return token.Token, nil
}

// DeleteToken removes one of the caller's own API tokens. The owner check is
// the point: the id came from the form with no constraint, so any logged-in
// user could revoke any other user's tokens by counting upwards.
func (s *UserService) DeleteToken(loginUser string, id string) error {
	if loginUser == "" {
		return common.NewError("not logged in")
	}
	db := database.GetDB()
	res := db.Where("id = ? AND user_id = (select id from users where username = ?)", id, loginUser).
		Delete(&model.Tokens{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return common.NewError("no such token")
	}
	return nil
}
