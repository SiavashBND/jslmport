package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// UserService serves the current user's account and profile.
type UserService struct {
	Repo  Repository
	Now   func() time.Time
	NewID func() uuid.UUID
}

func (s *UserService) Me(ctx context.Context, id uuid.UUID) (domain.User, error) {
	u, err := s.Repo.UserByID(ctx, id)
	if err != nil {
		return domain.User{}, err
	}
	if u == nil {
		return domain.User{}, apperr.NotFound("user not found")
	}
	return *u, nil
}

func (s *UserService) Permissions(ctx context.Context, id uuid.UUID) (roles, perms []string, err error) {
	roles, perms, err = s.Repo.RolesAndPermissions(ctx, id)
	if roles == nil {
		roles = []string{}
	}
	if perms == nil {
		perms = []string{}
	}
	return roles, perms, err
}

func (s *UserService) Profile(ctx context.Context, id uuid.UUID) (domain.Profile, error) {
	p, err := s.Repo.GetProfile(ctx, id)
	if err != nil {
		return domain.Profile{}, err
	}
	if p == nil {
		return domain.Profile{}, apperr.NotFound("profile not found")
	}
	return *p, nil
}

// Contact is what notification-service needs to text a user: the number,
// the language and whether they accept SMS. Only that service may read it
// (scope users:contact); it keeps none of it.
type Contact struct {
	UserID     uuid.UUID `json:"user_id"`
	Phone      string    `json:"phone"`
	Language   string    `json:"language"`
	SMSEnabled bool      `json:"sms_enabled"`
	Status     string    `json:"status"`
}

func (s *UserService) Contact(ctx context.Context, id uuid.UUID) (Contact, error) {
	u, err := s.Me(ctx, id)
	if err != nil {
		return Contact{}, err
	}
	p, err := s.Repo.GetProfile(ctx, id)
	if err != nil {
		return Contact{}, err
	}
	if p == nil {
		d := domain.DefaultProfile(id, u.CountryCode)
		p = &d
	}
	return Contact{UserID: u.ID, Phone: u.Phone, Language: p.Language, SMSEnabled: p.NotificationPrefs.SMS, Status: u.Status}, nil
}

func (s *UserService) UpdateProfile(ctx context.Context, p domain.Profile) (domain.Profile, error) {
	if err := p.Normalize(); err != nil {
		return domain.Profile{}, validation(err)
	}
	if err := s.Repo.SaveProfile(ctx, p); err != nil {
		return domain.Profile{}, err
	}
	return p, nil
}

func (s *UserService) Addresses(ctx context.Context, userID uuid.UUID) ([]domain.Address, error) {
	return s.Repo.ListAddresses(ctx, userID)
}

func (s *UserService) AddAddress(ctx context.Context, a domain.Address) (domain.Address, error) {
	if err := a.Normalize(); err != nil {
		return domain.Address{}, validation(err)
	}
	a.ID = uuid.Must(uuid.NewV7())
	if s.NewID != nil {
		a.ID = s.NewID()
	}
	a.CreatedAt = time.Now().UTC()
	if s.Now != nil {
		a.CreatedAt = s.Now().UTC()
	}
	err := s.Repo.Tx(ctx, func(tx TxRepo) error {
		n, err := tx.CountAddresses(ctx, a.UserID)
		if err != nil {
			return err
		}
		if n >= domain.MaxAddresses {
			return ErrTooManyAddresses
		}
		return tx.CreateAddress(ctx, a)
	})
	return a, err
}

func validation(err error) error {
	var fe domain.FieldErrors
	if errors.As(err, &fe) {
		d := make(map[string]any, len(fe))
		for k, v := range fe {
			d[k] = v
		}
		return apperr.Validation("invalid fields", map[string]any{"fields": d})
	}
	return apperr.Validation(err.Error(), nil)
}
