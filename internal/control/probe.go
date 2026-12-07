package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"agyrelay/internal/conv"
	"agyrelay/internal/gateway"
	"agyrelay/internal/pool"
	"agyrelay/internal/store"
	"agyrelay/internal/usage"
)

const accountTestKeyName = "test"

// ErrBusy reports that every worker slot is taken, so a test call was not
// made and no user session was evicted.
var ErrBusy = errors.New("all worker slots are busy: try again shortly")

// AccountTestResult is the model's answer to an account test.
type AccountTestResult struct {
	Model    string
	Slug     string
	Effort   string
	Reply    string
	Duration time.Duration
}

// TestAccount asks "who are you" through the account's own agy and returns
// the reply, bypassing pause, disabled, verification, no-proxy, and cooldown
// states so the administrator can verify the account directly. An empty model
// picks the cheapest model the account offers; otherwise model is a model id
// or slug it offers. The call is recorded under the test system key, so it
// shows on the Calls page but bills nobody.
func (c *Control) TestAccount(ctx context.Context, id, model string) (AccountTestResult, error) {
	account := c.cfg.Pool.Account(id)
	if account == nil {
		return AccountTestResult{}, store.ErrNotFound
	}

	prices := c.Settings().Prices
	resolve := func(catalog []conv.ModelInfo) (gateway.SystemCall, error) {
		if len(catalog) == 0 {
			return gateway.SystemCall{}, &InputError{"the account has no known models"}
		}
		target, err := pickTestModel(catalog, model, prices)
		if err != nil {
			return gateway.SystemCall{}, err
		}
		return gateway.SystemCall{
			Model:  target.model,
			Slug:   target.slug,
			Effort: target.effort,
			Group:  pool.QuotaGroup(target.model),
		}, nil
	}

	call := gateway.SystemCall{
		KeyHash: store.SystemKeyTest,
		KeyName: accountTestKeyName,
		Resolve: resolve,
	}
	if catalog := c.cfg.Gateway.AccountModels(id); len(catalog) > 0 {
		resolved, err := resolve(catalog)
		if err != nil {
			return AccountTestResult{}, err
		}
		call.Model, call.Slug, call.Effort, call.Group = resolved.Model, resolved.Slug, resolved.Effort, resolved.Group
	}

	if st := account.Status(); st.Verify && st.Turns == 0 {
		account.Restart()
	}
	if c.cfg.CloudCode != nil {
		c.cfg.CloudCode.ClearVerification(id)
	}
	wasDisabled := account.Status().Disabled != "" || account.Status().AuthRecheck != ""

	callCtx, cancel := context.WithTimeout(ctx, warmupCallTimeout)
	defer cancel()
	started := time.Now()
	probed, err := c.cfg.Gateway.Probe(callCtx, account, call)
	if wasDisabled && account.Status().Disabled == "" && account.Status().AuthRecheck == "" && c.cfg.Monitor != nil {
		c.cfg.Monitor.CancelAuthRecheck(id)
	}
	if errors.Is(err, gateway.ErrSlotsBusy) {
		return AccountTestResult{}, ErrBusy
	}
	if err != nil {
		return AccountTestResult{}, err
	}
	return AccountTestResult{Model: probed.Model, Slug: probed.Slug, Effort: probed.Effort, Reply: probed.Reply, Duration: time.Since(started)}, nil
}

// pickTestModel resolves model, an id or slug in catalog, to a call target;
// an empty model picks the cheapest one.
func pickTestModel(catalog []conv.ModelInfo, model string, prices []usage.Price) (warmupTarget, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return lowestEffortTarget(cheapestModel(catalog, prices)), nil
	}
	target, found := matchConfiguredModel(catalog, model)
	if !found {
		return warmupTarget{}, &InputError{fmt.Sprintf("the account does not offer %q", model)}
	}
	return target, nil
}
