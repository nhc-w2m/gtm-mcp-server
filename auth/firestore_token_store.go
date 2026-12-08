package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const firestoreAuthCollectionPrefix = "gtm_auth_"

// FirestoreTokenStore persists OAuth tokens, client registrations, pending
// OAuth state, and authorization codes in Firestore. Sensitive values are
// encrypted before they leave the process. Opaque token values are hashed when
// used as Firestore document IDs.
type FirestoreTokenStore struct {
	client *firestore.Client
	aead   cipher.AEAD
}

// NewFirestoreTokenStore uses Application Default Credentials, which lets
// Cloud Run use its attached runtime service account without a downloaded key.
// The encryption key must be a stable base64-encoded 32-byte value stored in a
// secret manager.
func NewFirestoreTokenStore(projectID, encryptionKey string) (*FirestoreTokenStore, error) {
	if encryptionKey == "" {
		return nil, errors.New("TOKEN_ENCRYPTION_KEY is required for Firestore token storage")
	}
	key, err := base64.StdEncoding.DecodeString(encryptionKey)
	if err != nil || len(key) != 32 {
		return nil, errors.New("TOKEN_ENCRYPTION_KEY must be base64-encoded 32-byte key material")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create token encryption cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create token encryption: %w", err)
	}
	client, err := firestore.NewClient(context.Background(), projectID)
	if err != nil {
		return nil, fmt.Errorf("create Firestore client: %w", err)
	}
	return &FirestoreTokenStore{client: client, aead: aead}, nil
}

func (s *FirestoreTokenStore) Close() error { return s.client.Close() }

func firestoreDocID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (s *FirestoreTokenStore) ref(collection, key string) *firestore.DocumentRef {
	return s.client.Collection(firestoreAuthCollectionPrefix + collection).Doc(firestoreDocID(key))
}

func (s *FirestoreTokenStore) encode(collection, key string, value any) (string, error) {
	plain, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("marshal Firestore token record: %w", err)
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate token encryption nonce: %w", err)
	}
	sealed := s.aead.Seal(nonce, nonce, plain, []byte(collection+":"+firestoreDocID(key)))
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (s *FirestoreTokenStore) decode(collection, key, payload string, value any) error {
	sealed, err := base64.RawStdEncoding.DecodeString(payload)
	if err != nil || len(sealed) < s.aead.NonceSize() {
		return errors.New("stored Firestore token record is malformed")
	}
	nonce, ciphertext := sealed[:s.aead.NonceSize()], sealed[s.aead.NonceSize():]
	plain, err := s.aead.Open(nil, nonce, ciphertext, []byte(collection+":"+firestoreDocID(key)))
	if err != nil {
		return fmt.Errorf("decrypt Firestore token record: %w", err)
	}
	if err := json.Unmarshal(plain, value); err != nil {
		return fmt.Errorf("decode Firestore token record: %w", err)
	}
	return nil
}

func (s *FirestoreTokenStore) read(ctx context.Context, collection, key string, value any) (bool, error) {
	snapshot, err := s.ref(collection, key).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	payload, err := snapshot.DataAt("payload")
	if err != nil {
		return false, fmt.Errorf("read Firestore token payload: %w", err)
	}
	encoded, ok := payload.(string)
	if !ok {
		return false, errors.New("stored Firestore token payload has invalid type")
	}
	if err := s.decode(collection, key, encoded, value); err != nil {
		return false, err
	}
	return true, nil
}

func (s *FirestoreTokenStore) write(ctx context.Context, collection, key string, value any, expiresAt time.Time) error {
	encoded, err := s.encode(collection, key, value)
	if err != nil {
		return err
	}
	data := map[string]any{"payload": encoded}
	if !expiresAt.IsZero() {
		// Configure Firestore TTL on expiresAt for the gtm_auth_* collections
		// if automatic cleanup of expired OAuth state is desired.
		data["expiresAt"] = expiresAt
	}
	_, err = s.ref(collection, key).Set(ctx, data)
	return err
}

func (s *FirestoreTokenStore) readInTransaction(tx *firestore.Transaction, collection, key string, value any) (bool, error) {
	snapshot, err := tx.Get(s.ref(collection, key))
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	payload, err := snapshot.DataAt("payload")
	if err != nil {
		return false, err
	}
	encoded, ok := payload.(string)
	if !ok {
		return false, errors.New("stored Firestore token payload has invalid type")
	}
	if err := s.decode(collection, key, encoded, value); err != nil {
		return false, err
	}
	return true, nil
}

func (s *FirestoreTokenStore) setInTransaction(tx *firestore.Transaction, collection, key string, value any, expiresAt time.Time) error {
	encoded, err := s.encode(collection, key, value)
	if err != nil {
		return err
	}
	data := map[string]any{"payload": encoded}
	if !expiresAt.IsZero() {
		data["expiresAt"] = expiresAt
	}
	return tx.Set(s.ref(collection, key), data)
}

func (s *FirestoreTokenStore) StoreToken(info *TokenInfo) error {
	if info == nil || info.AccessToken == "" {
		return errors.New("access token is required")
	}
	stored := issuedToken(info)
	ctx := context.Background()
	return s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		if err := s.setInTransaction(tx, "tokens", stored.AccessToken, stored, stored.RefreshExpiresAt); err != nil {
			return err
		}
		if stored.RefreshToken != "" {
			return s.setInTransaction(tx, "refresh_index", stored.RefreshToken, map[string]string{"access_token": stored.AccessToken}, stored.RefreshExpiresAt)
		}
		return nil
	})
}

func (s *FirestoreTokenStore) StoreAuthorizationCode(code *AuthorizationCode) error {
	if code == nil || code.State == "" {
		return ErrInvalidState
	}
	return s.write(context.Background(), "codes", code.State, code, code.ExpiresAt)
}

func (s *FirestoreTokenStore) ConsumeAuthorizationCode(code string) (*AuthorizationCode, error) {
	var result *AuthorizationCode
	err := s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var entry AuthorizationCode
		found, err := s.readInTransaction(tx, "codes", code, &entry)
		if err != nil {
			return err
		}
		if !found {
			return ErrInvalidState
		}
		if !time.Now().Before(entry.ExpiresAt) {
			return tx.Delete(s.ref("codes", code))
		}
		if err := tx.Delete(s.ref("codes", code)); err != nil {
			return err
		}
		result = &entry
		return nil
	})
	if err == nil && result == nil {
		err = ErrInvalidState
	}
	return result, err
}

func (s *FirestoreTokenStore) RotateToken(refreshToken string, successor *TokenInfo) error {
	if successor == nil || successor.AccessToken == "" || successor.RefreshToken == "" {
		return errors.New("invalid rotation successor")
	}
	return s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var index map[string]string
		found, err := s.readInTransaction(tx, "refresh_index", refreshToken, &index)
		if err != nil {
			return err
		}
		if !found || index == nil || index["access_token"] == "" {
			return ErrTokenNotFound
		}
		oldAccess := index["access_token"]
		var old TokenInfo
		found, err = s.readInTransaction(tx, "tokens", oldAccess, &old)
		if err != nil {
			return err
		}
		if !found || old.AccessToken != oldAccess || old.RefreshToken != refreshToken {
			return ErrTokenNotFound
		}
		if !old.RefreshExpiresAt.IsZero() && !time.Now().Before(old.RefreshExpiresAt) {
			return ErrTokenExpired
		}
		if successor.ClientID != old.ClientID {
			return errors.New("invalid rotation successor")
		}
		var accessCollision TokenInfo
		accessExists, err := s.readInTransaction(tx, "tokens", successor.AccessToken, &accessCollision)
		if err != nil {
			return err
		}
		var refreshCollision map[string]string
		refreshExists, err := s.readInTransaction(tx, "refresh_index", successor.RefreshToken, &refreshCollision)
		if err != nil {
			return err
		}
		if accessExists || refreshExists {
			return errors.New("token collision")
		}
		if err := s.setInTransaction(tx, "tokens", successor.AccessToken, issuedToken(successor), successor.RefreshExpiresAt); err != nil {
			return err
		}
		if err := s.setInTransaction(tx, "refresh_index", successor.RefreshToken, map[string]string{"access_token": successor.AccessToken}, successor.RefreshExpiresAt); err != nil {
			return err
		}
		tx.Delete(s.ref("tokens", oldAccess))
		tx.Delete(s.ref("refresh_index", refreshToken))
		return nil
	})
}

func (s *FirestoreTokenStore) GetTokenByAccess(accessToken string) (*TokenInfo, error) {
	info, err := s.GetTokenByAccessIncludeExpired(accessToken)
	if err != nil {
		return nil, err
	}
	if time.Now().After(info.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	return info, nil
}

func (s *FirestoreTokenStore) GetTokenByAccessIncludeExpired(accessToken string) (*TokenInfo, error) {
	var info TokenInfo
	found, err := s.read(context.Background(), "tokens", accessToken, &info)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrTokenNotFound
	}
	if info.AccessToken != accessToken {
		return nil, ErrTokenNotFound
	}
	return &info, nil
}

func (s *FirestoreTokenStore) GetTokenByRefresh(refreshToken string) (*TokenInfo, error) {
	var result *TokenInfo
	err := s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var index map[string]string
		found, err := s.readInTransaction(tx, "refresh_index", refreshToken, &index)
		if err != nil {
			return err
		}
		if !found || index == nil || index["access_token"] == "" {
			return ErrTokenNotFound
		}
		var info TokenInfo
		found, err = s.readInTransaction(tx, "tokens", index["access_token"], &info)
		if err != nil {
			return err
		}
		if !found || info.AccessToken != index["access_token"] || info.RefreshToken != refreshToken {
			return ErrTokenNotFound
		}
		if !info.RefreshExpiresAt.IsZero() && time.Now().After(info.RefreshExpiresAt) {
			return ErrTokenExpired
		}
		result = &info
		return nil
	})
	return result, err
}

func (s *FirestoreTokenStore) DeleteToken(accessToken string) error {
	return s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var info TokenInfo
		found, err := s.readInTransaction(tx, "tokens", accessToken, &info)
		if err != nil || !found {
			return err
		}
		var index map[string]string
		indexFound := false
		if info.RefreshToken != "" {
			indexFound, err = s.readInTransaction(tx, "refresh_index", info.RefreshToken, &index)
			if err != nil {
				return err
			}
		}
		if info.AccessToken != accessToken {
			return ErrTokenNotFound
		}
		if err := tx.Delete(s.ref("tokens", accessToken)); err != nil {
			return err
		}
		if indexFound && index != nil && index["access_token"] == accessToken {
			if err := tx.Delete(s.ref("refresh_index", info.RefreshToken)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *FirestoreTokenStore) updateToken(accessToken string, update func(*TokenInfo) error) error {
	return s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var info TokenInfo
		found, err := s.readInTransaction(tx, "tokens", accessToken, &info)
		if err != nil {
			return err
		}
		if !found {
			return ErrTokenNotFound
		}
		if err := update(&info); err != nil {
			return err
		}
		return s.setInTransaction(tx, "tokens", accessToken, &info, info.RefreshExpiresAt)
	})
}

func (s *FirestoreTokenStore) UpdateGoogleToken(accessToken string, googleToken *oauth2.Token) error {
	if googleToken == nil {
		return errors.New("googleToken cannot be nil")
	}
	return s.updateToken(accessToken, func(info *TokenInfo) error { info.GoogleToken = googleToken; return nil })
}

func (s *FirestoreTokenStore) ExtendTokenExpiry(accessToken string, newExpiry time.Time) error {
	return s.updateToken(accessToken, func(info *TokenInfo) error { info.ExpiresAt = newExpiry; return nil })
}

func (s *FirestoreTokenStore) StoreState(state *AuthState) error {
	if state == nil || state.State == "" {
		return ErrInvalidState
	}
	return s.write(context.Background(), "states", state.State, state, state.CreatedAt.Add(10*time.Minute))
}

func (s *FirestoreTokenStore) GetState(stateValue string) (*AuthState, error) {
	var state AuthState
	found, err := s.read(context.Background(), "states", stateValue, &state)
	if err != nil {
		return nil, err
	}
	if !found || time.Since(state.CreatedAt) > 10*time.Minute {
		return nil, ErrInvalidState
	}
	return &state, nil
}

func (s *FirestoreTokenStore) ConsumeState(stateValue string) (*AuthState, error) {
	var result *AuthState
	err := s.client.RunTransaction(context.Background(), func(ctx context.Context, tx *firestore.Transaction) error {
		var state AuthState
		found, err := s.readInTransaction(tx, "states", stateValue, &state)
		if err != nil {
			return err
		}
		if !found {
			return ErrInvalidState
		}
		if time.Since(state.CreatedAt) > 10*time.Minute {
			return tx.Delete(s.ref("states", stateValue))
		}
		if err := tx.Delete(s.ref("states", stateValue)); err != nil {
			return err
		}
		result = &state
		return nil
	})
	if err == nil && result == nil {
		err = ErrInvalidState
	}
	return result, err
}

func (s *FirestoreTokenStore) DeleteState(stateValue string) error {
	_, err := s.ref("states", stateValue).Delete(context.Background())
	return err
}

func (s *FirestoreTokenStore) StoreClient(client *ClientInfo) error {
	if client == nil || client.ClientID == "" {
		return ErrClientNotFound
	}
	return s.write(context.Background(), "clients", client.ClientID, client, time.Time{})
}

func (s *FirestoreTokenStore) GetClient(clientID string) (*ClientInfo, error) {
	var client ClientInfo
	found, err := s.read(context.Background(), "clients", clientID, &client)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrClientNotFound
	}
	return &client, nil
}

func (s *FirestoreTokenStore) DeleteClient(clientID string) error {
	_, err := s.ref("clients", clientID).Delete(context.Background())
	return err
}
