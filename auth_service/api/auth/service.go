package auth

import (
	"context"
	"crypto/rsa"
	"sync"
	"time"

	"github.com/afteracademy/gomicro/auth-service/api/auth/dto"
	"github.com/afteracademy/gomicro/auth-service/api/auth/model"
	"github.com/afteracademy/gomicro/auth-service/api/user"
	userModel "github.com/afteracademy/gomicro/auth-service/api/user/model"
	"github.com/afteracademy/gomicro/auth-service/config"
	"github.com/afteracademy/gomicro/auth-service/utils"
	"github.com/afteracademy/goserve/v2/network"
	"github.com/afteracademy/goserve/v2/postgres"
	"github.com/afteracademy/goserve/v2/utility"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

type Service interface {
	Authenticate(token string) (*userModel.User, *model.Keystore, error)
	Authorize(user *userModel.User, roles ...string) error
	SignUpBasic(signUpDto *dto.SignUpBasic) (*dto.UserAuth, error)
	SignInBasic(signInDto *dto.SignInBasic) (*dto.UserAuth, error)
	RenewToken(tokenRefreshDto *dto.TokenRefresh, accessToken string) (*dto.Tokens, error)
	SignOut(keystore *model.Keystore) error
	IsEmailRegisted(email string) bool
	GenerateToken(user *userModel.User) (string, string, error)
	FetchKeystore(client *userModel.User, primaryKey string) (*model.Keystore, error)
	VerifyToken(tokenStr string) (*jwt.RegisteredClaims, error)
	DecodeToken(tokenStr string) (*jwt.RegisteredClaims, error)
	SignToken(claims jwt.RegisteredClaims) (string, error)
	ValidateClaims(claims *jwt.RegisteredClaims) bool
	FetchApiKey(key string) (*model.ApiKey, error)

	/*--------only for tests----------*/
	CreateApiKey(key string, version int, permissions []model.Permission, comments []string) (*model.ApiKey, error)
	DeleteApiKey(apikey *model.ApiKey) (bool, error)
	/*--------------------------------*/
}

type service struct {
	db          postgres.Database
	userService user.Service
	// token
	rsaPrivateKey        *rsa.PrivateKey
	rsaPublicKey         *rsa.PublicKey
	accessTokenValidity  time.Duration
	refreshTokenValidity time.Duration
	tokenIssuer          string
	tokenAudience        string
}

// rotateInsertHook, when non-nil, runs inside the renewal transaction after
// the old record was deleted and before the replacement is written. It lets
// tests simulate a database write failure on the replacement record. It is
// guarded by rotateInsertHookMu so tests stay race-free.
var (
	rotateInsertHook   func() error
	rotateInsertHookMu sync.RWMutex
)

func runRotateInsertHook() error {
	rotateInsertHookMu.RLock()
	hook := rotateInsertHook
	rotateInsertHookMu.RUnlock()
	if hook == nil {
		return nil
	}
	return hook()
}

// SetRotateInsertHookForTest installs (or clears) the hook that runs between
// invalidating the old keystore record and writing its replacement. It exists
// only so tests can exercise the rollback path and must not be used in
// production code.
func SetRotateInsertHookForTest(hook func() error) {
	rotateInsertHookMu.Lock()
	rotateInsertHook = hook
	rotateInsertHookMu.Unlock()
}

func NewService(
	db postgres.Database,
	env *config.Env,
	userService user.Service,
) Service {
	privatePem, err := utils.LoadPEMFileInto(env.RSAPrivateKeyPath)
	if err != nil {
		panic(err)
	}
	rsaPrivateKey, err := jwt.ParseRSAPrivateKeyFromPEM(privatePem)
	if err != nil {
		panic(err)
	}

	publicPem, err := utils.LoadPEMFileInto(env.RSAPublicKeyPath)
	if err != nil {
		panic(err)
	}

	rsaPublicKey, err := jwt.ParseRSAPublicKeyFromPEM(publicPem)
	if err != nil {
		panic(err)
	}

	return &service{
		userService: userService,
		db:          db,
		// token key
		rsaPrivateKey: rsaPrivateKey,
		rsaPublicKey:  rsaPublicKey,
		// token claim
		accessTokenValidity:  time.Duration(env.AccessTokenValiditySec),
		refreshTokenValidity: time.Duration(env.RefreshTokenValiditySec),
		tokenIssuer:          env.TokenIssuer,
		tokenAudience:        env.TokenAudience,
	}
}

func (s *service) Authenticate(authToken string) (*userModel.User, *model.Keystore, error) {
	if len(authToken) == 0 {
		return nil, nil, network.NewUnauthorizedError("permission denied: missing Authorization", nil)
	}

	token := utils.ExtractBearerToken(authToken)
	if token == "" {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid Authorization", nil)
	}

	claims, err := s.VerifyToken(token)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError(err.Error(), err)
	}

	valid := s.ValidateClaims(claims)
	if !valid {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid claims", nil)
	}

	userId, err := uuid.Parse(claims.Subject)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid claims subject", nil)
	}

	user, err := s.userService.FetchUserById(userId)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: claims subject does not exists", err)
	}

	keystore, err := s.FetchKeystore(user, claims.ID)
	if err != nil || keystore == nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid access token", err)
	}

	return user, keystore, nil
}

func (s *service) Authorize(user *userModel.User, roleNames ...string) error {
	if len(roleNames) == 0 {
		return network.NewForbiddenError("permission denied: role missing", nil)
	}

	hasRole := false
	for _, code := range roleNames {
		for _, role := range user.Roles {
			if role.Code == userModel.RoleCode(code) {
				hasRole = true
				break
			}
		}
		if hasRole {
			break
		}
	}

	if !hasRole {
		return network.NewForbiddenError("permission denied: does not have suffient role", nil)
	}
	return nil
}

func (s *service) SignUpBasic(signUpDto *dto.SignUpBasic) (*dto.UserAuth, error) {
	exists := s.IsEmailRegisted(signUpDto.Email)
	if exists {
		return nil, network.NewBadRequestError("user already registered", nil)
	}

	role, err := s.userService.FetchRoleByCode(userModel.RoleCodeLearner)
	if err != nil {
		return nil, err
	}
	roles := make([]*userModel.Role, 1)
	roles[0] = role

	hashed, err := bcrypt.GenerateFromPassword([]byte(signUpDto.Password), 5)
	if err != nil {
		return nil, err
	}

	user, err := s.userService.CreateUser(signUpDto.Email, string(hashed), signUpDto.Name, signUpDto.ProfilePicUrl, roles)
	if err != nil {
		return nil, err
	}

	accessToken, refreshToken, err := s.GenerateToken(user)
	if err != nil {
		return nil, err
	}

	tokens := dto.NewTokens(accessToken, refreshToken)
	return dto.NewUserAuth(user, tokens), nil
}

func (s *service) SignInBasic(signInDto *dto.SignInBasic) (*dto.UserAuth, error) {
	user, err := s.userService.FetchUserByEmail(signInDto.Email)
	if err != nil {
		return nil, network.NewNotFoundError("user not registerd", err)
	}

	err = bcrypt.CompareHashAndPassword([]byte(*user.Password), []byte(signInDto.Password))
	if err != nil {
		return nil, network.NewUnauthorizedError("wrong password", err)
	}

	accessToken, refreshToken, err := s.GenerateToken(user)
	if err != nil {
		return nil, err
	}

	tokens := dto.NewTokens(accessToken, refreshToken)
	return dto.NewUserAuth(user, tokens), nil
}

func (s *service) SignOut(keystore *model.Keystore) error {
	ctx := context.Background()

	// Deleting the exact record the caller authenticated as keeps signout
	// and renewal mutually exclusive: whichever transaction removes the row
	// first wins, and the loser's statement simply affects no rows.
	query := `
		DELETE FROM keystore
		WHERE id = $1
		  AND user_id = $2
		  AND status = TRUE
	`

	_, err := s.db.Pool().Exec(ctx, query, keystore.ID, keystore.UserID)
	return err
}

func (s *service) IsEmailRegisted(email string) bool {
	exists, _ := s.userService.IsEmailExists(email)
	return exists
}

func (s *service) RenewToken(tokenRefreshDto *dto.TokenRefresh, accessToken string) (*dto.Tokens, error) {
	ctx := context.Background()

	// The access token is only used to prove possession of the current
	// session; it may legitimately be expired at this point, so its
	// signature is verified while the expiry check is skipped.
	accessClaims, err := s.DecodeToken(accessToken)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid access token", err)
	}

	valid := s.ValidateClaims(accessClaims)
	if !valid {
		return nil, network.NewUnauthorizedError("permission denied: invalid access claims", nil)
	}

	refreshClaims, err := s.VerifyToken(tokenRefreshDto.RefreshToken)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh token", err)
	}

	valid = s.ValidateClaims(refreshClaims)
	if !valid {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims", nil)
	}

	if accessClaims.Subject != refreshClaims.Subject {
		return nil, network.NewUnauthorizedError("permission denied: access and refresh claims mismatch", nil)
	}

	userId, err := uuid.Parse(refreshClaims.Subject)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims subject", nil)
	}

	user, err := s.userService.FetchUserById(userId)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims subject", err)
	}

	primaryKey, err := utility.GenerateRandomString(32)
	if err != nil {
		return nil, err
	}
	secondaryKey, err := utility.GenerateRandomString(32)
	if err != nil {
		return nil, err
	}

	// Validation, invalidation of the old record and creation of the new
	// record all happen inside one transaction so that concurrent
	// renewals/signouts can only ever observe one of two outcomes: the
	// session is gone, or exactly one replacement session exists.
	accessToken, refreshToken, err := s.rotateKeystore(
		ctx,
		user,
		accessClaims.ID,
		refreshClaims.ID,
		primaryKey,
		secondaryKey,
	)
	if err != nil {
		return nil, err
	}

	return dto.NewTokens(accessToken, refreshToken), nil
}

func (s *service) rotateKeystore(
	ctx context.Context,
	client *userModel.User,
	oldPrimaryKey string,
	oldSecondaryKey string,
	newPrimaryKey string,
	newSecondaryKey string,
) (string, string, error) {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return "", "", err
	}
	// The rollback is a no-op once the transaction has been committed.
	defer func() { _ = tx.Rollback(ctx) }()

	// The old record is only removed when the supplied key pair still
	// identifies one active session of this user. A concurrent renewal or
	// signout that already consumed it leaves zero rows here, which makes
	// this request fail without creating a replacement session. The old
	// row is locked for the duration of the transaction, so duplicate
	// submissions of the same refresh token serialize and at most one
	// succeeds.
	const deleteQuery = `
		DELETE FROM keystore
		WHERE user_id = $1
		  AND p_key = $2
		  AND s_key = $3
		  AND status = TRUE
	`

	tag, err := tx.Exec(ctx, deleteQuery, client.ID, oldPrimaryKey, oldSecondaryKey)
	if err != nil {
		return "", "", err
	}

	if tag.RowsAffected() == 0 {
		return "", "", network.NewUnauthorizedError("permission denied: session is no longer active", nil)
	}

	// Allow tests to simulate a failure between deleting the old record and
	// writing the replacement. The deferred rollback then restores the old
	// record, which is exactly what we want to verify.
	if err := runRotateInsertHook(); err != nil {
		return "", "", err
	}

	// The new record is written in the same transaction. If this fails the
	// transaction rolls back and the old record stays intact and usable.
	const insertQuery = `
		INSERT INTO keystore (
			user_id,
			p_key,
			s_key
		)
		VALUES ($1, $2, $3)
	`

	_, err = tx.Exec(ctx, insertQuery, client.ID, newPrimaryKey, newSecondaryKey)
	if err != nil {
		return "", "", err
	}

	// Sign the new token pair before committing so a signing failure also
	// rolls the transaction back instead of leaving a dangling record.
	accessToken, refreshToken, err := s.signTokenPair(client, newPrimaryKey, newSecondaryKey)
	if err != nil {
		return "", "", err
	}

	if err := tx.Commit(ctx); err != nil {
		return "", "", err
	}

	return accessToken, refreshToken, nil
}

func (s *service) GenerateToken(user *userModel.User) (string, string, error) {
	ctx := context.Background()
	primaryKey, err := utility.GenerateRandomString(32)
	if err != nil {
		return "", "", err
	}
	secondaryKey, err := utility.GenerateRandomString(32)
	if err != nil {
		return "", "", err
	}

	_, err = s.CreateKeystore(ctx, user, primaryKey, secondaryKey)
	if err != nil {
		return "", "", err
	}

	return s.signTokenPair(user, primaryKey, secondaryKey)
}

func (s *service) signTokenPair(user *userModel.User, primaryKey string, secondaryKey string) (string, string, error) {
	now := jwt.NewNumericDate(time.Now())

	accessTokenClaims := jwt.RegisteredClaims{
		Issuer:    s.tokenIssuer,
		Subject:   user.ID.String(),
		Audience:  []string{s.tokenAudience},
		IssuedAt:  now,
		NotBefore: now,
		ExpiresAt: jwt.NewNumericDate(now.Add(s.accessTokenValidity * time.Second)),
		ID:        primaryKey,
	}

	refreshTokenClaims := jwt.RegisteredClaims{
		Issuer:    s.tokenIssuer,
		Subject:   user.ID.String(),
		Audience:  []string{s.tokenAudience},
		IssuedAt:  now,
		NotBefore: now,
		ExpiresAt: jwt.NewNumericDate(now.Add(s.refreshTokenValidity * time.Second)),
		ID:        secondaryKey,
	}

	accessToken, err := s.SignToken(accessTokenClaims)
	if err != nil {
		return "", "", err
	}

	refreshToken, err := s.SignToken(refreshTokenClaims)
	if err != nil {
		return "", "", err
	}

	return accessToken, refreshToken, nil
}

func (s *service) GenerateKeystore(
	client *userModel.User,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {
	return s.CreateKeystore(context.Background(), client, primaryKey, secondaryKey)
}

func (s *service) CreateKeystore(
	ctx context.Context,
	client *userModel.User,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {

	var ks = model.Keystore{}

	query := `
		INSERT INTO keystore (
			user_id,
			p_key,
			s_key
		)
		VALUES ($1, $2, $3)
		RETURNING
			id,
			created_at,
			updated_at
	`

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		client.ID,
		primaryKey,
		secondaryKey,
	).Scan(
		&ks.ID,
		&ks.CreatedAt,
		&ks.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) FetchKeystore(
	client *userModel.User,
	primaryKey string,
) (*model.Keystore, error) {
	ctx := context.Background()
	query := `
		SELECT
			id,
			user_id,
			p_key,
			s_key,
			status,
			created_at,
			updated_at
		FROM keystore
		WHERE user_id = $1
		  AND p_key = $2
		  AND status = TRUE
	`

	var ks model.Keystore

	err := s.db.Pool().QueryRow(ctx, query, client.ID, primaryKey).
		Scan(
			&ks.ID,
			&ks.UserID,
			&ks.PrimaryKey,
			&ks.SecondaryKey,
			&ks.Status,
			&ks.CreatedAt,
			&ks.UpdatedAt,
		)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) SignToken(claims jwt.RegisteredClaims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(s.rsaPrivateKey)
	if err != nil {
		return "", err
	}
	return signed, nil
}

func (s *service) VerifyToken(tokenStr string) (*jwt.RegisteredClaims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &jwt.RegisteredClaims{}, func(tkn *jwt.Token) (any, error) {
		return s.rsaPublicKey, nil
	})
	if err != nil {
		return nil, err
	}

	if token.Valid {
		if claims, ok := token.Claims.(*jwt.RegisteredClaims); ok {
			return claims, nil
		}
	}

	return nil, jwt.ErrTokenMalformed
}

func (s *service) DecodeToken(tokenStr string) (*jwt.RegisteredClaims, error) {
	// Signature is verified but temporal claim validation is skipped: this
	// is used for the access token during renewal, where an expired access
	// token may still be presented alongside a valid refresh token.
	token, err := jwt.ParseWithClaims(
		tokenStr,
		&jwt.RegisteredClaims{},
		func(tkn *jwt.Token) (any, error) {
			return s.rsaPublicKey, nil
		},
		jwt.WithoutClaimsValidation(),
	)
	if err != nil {
		return nil, err
	}

	if token == nil {
		return nil, jwt.ErrTokenMalformed
	}

	if claims, ok := token.Claims.(*jwt.RegisteredClaims); ok {
		return claims, nil
	}

	return nil, jwt.ErrTokenMalformed
}

func (s *service) ValidateClaims(claims *jwt.RegisteredClaims) bool {
	invalid := claims.Issuer != s.tokenIssuer ||
		claims.Subject == "" ||
		len(claims.Audience) == 0 ||
		claims.Audience[0] != s.tokenAudience ||
		claims.NotBefore == nil ||
		claims.ExpiresAt == nil ||
		claims.ID == ""

	if invalid {
		return false
	}

	err := uuid.Validate(claims.Subject)
	return err == nil
}

func (s *service) FetchApiKey(
	key string,
) (*model.ApiKey, error) {
	ctx := context.Background()
	query := `
		SELECT
			id,
			key,
			permissions,
			comments,
			version,
			status,
			created_at,
			updated_at
		FROM api_keys
		WHERE key = $1
		  AND status = TRUE
	`

	var apiKey model.ApiKey

	err := s.db.Pool().QueryRow(ctx, query, key).
		Scan(
			&apiKey.ID,
			&apiKey.Key,
			&apiKey.Permissions,
			&apiKey.Comments,
			&apiKey.Version,
			&apiKey.Status,
			&apiKey.CreatedAt,
			&apiKey.UpdatedAt,
		)

	if err != nil {
		return nil, err
	}

	return &apiKey, nil
}

func (s *service) CreateApiKey(
	key string,
	version int,
	permissions []model.Permission,
	comments []string,
) (*model.ApiKey, error) {
	ctx := context.Background()
	var apiKey model.ApiKey

	query := `
		INSERT INTO api_keys (
			key,
			permissions,
			comments,
			version
		)
		VALUES ($1, $2, $3, $4)
		RETURNING
			id,
			key,
			permissions,
			comments,
			version,
			status,
			created_at,
			updated_at
	`

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		key,
		permissions,
		comments,
		version,
	).Scan(
		&apiKey.ID,
		&apiKey.Key,
		&apiKey.Permissions,
		&apiKey.Comments,
		&apiKey.Version,
		&apiKey.Status,
		&apiKey.CreatedAt,
		&apiKey.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &apiKey, nil
}

func (s *service) DeleteApiKey(
	apiKey *model.ApiKey,
) (bool, error) {
	ctx := context.Background()
	query := `
		DELETE FROM api_keys
		WHERE id = $1
	`

	tag, err := s.db.Pool().Exec(ctx, query, apiKey.ID)
	if err != nil {
		return false, err
	}

	return tag.RowsAffected() > 0, nil
}
