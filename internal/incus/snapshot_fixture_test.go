package incus

import (
	"context"
	"errors"
)

// HTTP fixtures express Service operations exclusively through ReadVIP and
// Commit. Even fixture setup creates a closed reservation before enabling it.
func (c *Client) serviceSnapshot(ctx context.Context, res Reservation) (Snapshot, error) {
	old, err := c.ReadVIP(ctx, res.Owner.DeploymentUID, res.VIP)
	if err == nil && old.Exists && old.Owner != res.Owner {
		return Snapshot{}, ErrConflict
	}
	return old, err
}
func (c *Client) ensureRules(ctx context.Context, res Reservation, rules Rules) error {
	old, err := c.serviceSnapshot(ctx, res)
	if err != nil {
		return err
	}
	if !old.Exists {
		next := old.Clone()
		next.Exists = true
		next.Owner = res.Owner
		if err := c.Commit(ctx, old, next, ""); err != nil {
			return err
		}
		if EqualRules(rules, Rules{}) {
			return nil
		}
	}
	return c.replaceRules(ctx, res, rules)
}
func (c *Client) stopRules(ctx context.Context, res Reservation) error {
	return c.replaceRules(ctx, res, Rules{})
}
func (c *Client) replaceRules(ctx context.Context, res Reservation, rules Rules) error {
	old, err := c.serviceSnapshot(ctx, res)
	if err != nil {
		return err
	}
	if !old.Exists {
		return ErrNotFound
	}
	next := old.Clone()
	next.Rules = rules
	return c.Commit(ctx, old, next, "")
}
func (c *Client) deleteOwned(ctx context.Context, res Reservation) error {
	old, err := c.serviceSnapshot(ctx, res)
	if errors.Is(err, ErrConflict) {
		return nil
	}
	if err != nil || !old.Exists {
		return err
	}
	next := old.Clone()
	next.Owner = ServiceOwner{DeploymentUID: res.Owner.DeploymentUID}
	next.Rules = Rules{}
	next.Exists = false
	return c.Commit(ctx, old, next, "")
}
