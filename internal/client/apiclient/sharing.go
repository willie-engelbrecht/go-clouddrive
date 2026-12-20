package apiclient

import (
	"context"
	"fmt"
	"net/url"

	"go-clouddrive/internal/shared/proto"
)

func (c *Client) CreateShare(ctx context.Context, req proto.CreateShareRequest) (*proto.Space, error) {
	var out proto.Space
	return &out, c.doJSON(ctx, "POST", "/shares", req, &out)
}

// PublicKey fetches the key to seal space keys to for username.
func (c *Client) PublicKey(ctx context.Context, username string) ([]byte, error) {
	var out proto.PublicKey
	err := c.doJSON(ctx, "GET", "/users/"+url.PathEscape(username)+"/public-key", nil, &out)
	return out.Key, err
}

func (c *Client) Members(ctx context.Context, space int64) ([]proto.Member, error) {
	var out []proto.Member
	err := c.doJSON(ctx, "GET", fmt.Sprintf("/spaces/%d/members", space), nil, &out)
	return out, err
}

func (c *Client) AddMember(ctx context.Context, space int64, req proto.AddMemberRequest) error {
	return c.doJSON(ctx, "POST", fmt.Sprintf("/spaces/%d/members", space), req, nil)
}

func (c *Client) SetVaultPassword(ctx context.Context, space int64, keys map[int64][]byte) error {
	return c.doJSON(ctx, "PUT", fmt.Sprintf("/spaces/%d/vault-password", space), proto.VaultPasswordRequest{Keys: keys}, nil)
}

func (c *Client) SetVaultRecovery(ctx context.Context, space int64, key []byte) error {
	return c.doJSON(ctx, "PUT", fmt.Sprintf("/spaces/%d/vault-recovery", space), proto.VaultRecoveryRequest{Recovery: key}, nil)
}

func (c *Client) RemoveMember(ctx context.Context, space, userID int64) error {
	return c.doJSON(ctx, "DELETE", fmt.Sprintf("/spaces/%d/members/%d", space, userID), nil, nil)
}

func (c *Client) LeaveShare(ctx context.Context, space int64) error {
	return c.doJSON(ctx, "DELETE", fmt.Sprintf("/spaces/%d/members/me", space), nil, nil)
}

func (c *Client) DeleteShare(ctx context.Context, space int64) error {
	return c.doJSON(ctx, "DELETE", fmt.Sprintf("/spaces/%d", space), nil, nil)
}
