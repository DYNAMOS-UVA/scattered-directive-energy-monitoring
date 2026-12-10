package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// policyChangeSteward is the steward whose agreement the policy_removal and
// policy_reintroduction rounds change. It is the client of the removal demos.
const policyChangeSteward = "clientthree"

const policyChangeTimeout = 60 * time.Second

// policyChange changes a steward's agreement through the orchestrator, the same
// path as PUT /api/v1/policyEnforcer/{steward}. The orchestrator re-evaluates the
// running jobs, and the verdict reaches the job as a policyUpdate event.
//
// A change waits for the policy enforcer, which takes seconds, so the changes run
// one after the other on a worker and the training rounds do not wait for them.
type policyChange struct {
	steward  string
	userName string
	original string // the model before the removal, empty when nothing is removed
	changes  chan func()
	done     chan struct{}
}

func startPolicyChange(steward string, userName string) *policyChange {
	p := &policyChange{
		steward:  steward,
		userName: userName,
		changes:  make(chan func(), 2),
		done:     make(chan struct{}),
	}

	go func() {
		for change := range p.changes {
			change()
		}
		close(p.done)
	}()

	return p
}

// requestRemoval queues the removal of the user's relation from the steward's model.
func (p *policyChange) requestRemoval() {
	p.changes <- func() {
		logger.Sugar().Infof("Removing the policy of %s for user %q", p.steward, p.userName)
		if err := p.remove(context.Background()); err != nil {
			logger.Sugar().Errorf("Policy removal failed: %v", err)
		}
	}
}

// requestRestore queues the upload of the model from before the removal.
func (p *policyChange) requestRestore() {
	p.changes <- func() {
		logger.Sugar().Infof("Reintroducing the policy of %s for user %q", p.steward, p.userName)
		if err := p.restore(context.Background()); err != nil {
			logger.Sugar().Errorf("Policy reintroduction failed: %v", err)
		}
	}
}

// finish waits for the queued changes. A removal without a reintroduction must
// not outlive the job, or the next jobs start without the steward.
func (p *policyChange) finish() {
	close(p.changes)
	<-p.done

	if p.original != "" {
		logger.Sugar().Infof("Restoring the policy of %s after the job", p.steward)
		if err := p.restore(context.Background()); err != nil {
			logger.Sugar().Errorf("Policy restore failed: %v", err)
		}
	}
}

// remove uploads the steward's model without the lines of the user's relation.
func (p *policyChange) remove(ctx context.Context) error {
	if p.original != "" {
		return fmt.Errorf("the policy of %s is already removed", p.steward)
	}

	model, err := readStewardModel(ctx, p.steward)
	if err != nil {
		return err
	}

	revoked, removed := withoutRelation(model, p.userName)
	if removed == 0 {
		return fmt.Errorf("the model of %s has no relation for user %q", p.steward, p.userName)
	}

	if err := putStewardModel(ctx, p.steward, revoked); err != nil {
		return err
	}

	p.original = model
	return nil
}

// restore uploads the model that was in place before the removal.
func (p *policyChange) restore(ctx context.Context) error {
	if p.original == "" {
		return fmt.Errorf("the policy of %s was not removed", p.steward)
	}

	if err := putStewardModel(ctx, p.steward, p.original); err != nil {
		return err
	}

	p.original = ""
	return nil
}

// withoutRelation drops every line that names the user. The whole relation goes,
// because each relation-allows-* fact depends on has-relation.
func withoutRelation(model string, userName string) (string, int) {
	quoted := fmt.Sprintf("%q", userName)
	lines := strings.Split(model, "\n")
	kept := lines[:0]
	removed := 0

	for _, line := range lines {
		if strings.Contains(line, quoted) {
			removed++
			continue
		}
		kept = append(kept, line)
	}

	return strings.Join(kept, "\n"), removed
}

func readStewardModel(ctx context.Context, steward string) (string, error) {
	key := "/policyEnforcer/eflintModels/" + steward

	resp, err := etcdClient.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read %s from etcd: %w", key, err)
	}
	if len(resp.Kvs) == 0 || len(resp.Kvs[0].Value) == 0 {
		return "", fmt.Errorf("no eFLINT model in etcd at %s", key)
	}

	return string(resp.Kvs[0].Value), nil
}

func putStewardModel(ctx context.Context, steward string, model string) error {
	ctx, cancel := context.WithTimeout(ctx, policyChangeTimeout)
	defer cancel()

	url := fmt.Sprintf("%s/policyEnforcer/%s", orchestratorURL, steward)
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewBufferString(model))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "text/plain")

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("PUT %s: %w", url, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("PUT %s: HTTP %d: %s", url, response.StatusCode, strings.TrimSpace(string(body)))
	}

	return nil
}
