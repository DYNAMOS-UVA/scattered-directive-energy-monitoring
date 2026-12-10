package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

// policyWatcher collects the verdicts the orchestrator forwards whenever a
// policy changes while a VFL job runs. The latest verdict per provider wins, and
// the training loop applies it at the next round boundary. Handlers only update
// this state, so the message consumer is never blocked by a running job.
type policyWatcher struct {
	mu           sync.Mutex
	revoked      map[string]bool
	pending      bool
	pendingSince time.Time
	events       int
	applied      int
	maxLag       time.Duration
}

var (
	policyWatchers      = map[string]*policyWatcher{}
	policyWatchersMutex sync.Mutex
)

func policyWatcherKey(userName string) string {
	return strings.ToLower(userName)
}

// registerPolicyWatcher starts collecting policy updates for a user's job. Only
// one VFL job runs at a time, so a new registration replaces an older one.
func registerPolicyWatcher(userName string) *policyWatcher {
	w := &policyWatcher{revoked: map[string]bool{}}

	policyWatchersMutex.Lock()
	policyWatchers[policyWatcherKey(userName)] = w
	policyWatchersMutex.Unlock()

	return w
}

func unregisterPolicyWatcher(userName string, w *policyWatcher) {
	policyWatchersMutex.Lock()
	defer policyWatchersMutex.Unlock()

	if policyWatchers[policyWatcherKey(userName)] == w {
		delete(policyWatchers, policyWatcherKey(userName))
	}
}

// dispatchPolicyUpdate hands an update to the watcher of its user, if a job is running.
func dispatchPolicyUpdate(update *pb.PolicyUpdate) bool {
	if update.GetUser() == nil {
		logger.Sugar().Warn("Ignoring policyUpdate without a user")
		return false
	}

	policyWatchersMutex.Lock()
	w, ok := policyWatchers[policyWatcherKey(update.User.UserName)]
	policyWatchersMutex.Unlock()

	if !ok {
		logger.Sugar().Debugf("No running job for policyUpdate of user %q", update.User.UserName)
		return false
	}

	return w.record(update.ValidationResponse)
}

// record stores a verdict. Providers the enforcer did not evaluate stay as they
// were, so an update that mentions none of them is ignored.
func (w *policyWatcher) record(vr *pb.ValidationResponse) bool {
	if vr == nil || (len(vr.InvalidDataproviders) == 0 && len(vr.ValidDataproviders) == 0) {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	for _, name := range vr.InvalidDataproviders {
		w.revoked[strings.ToLower(name)] = true
	}
	for name := range vr.ValidDataproviders {
		w.revoked[strings.ToLower(name)] = false
	}

	w.events++
	if !w.pending {
		w.pending = true
		w.pendingSince = time.Now()
	}

	return true
}

// takeRevoked returns a snapshot of the revoked providers when a verdict arrived
// since the last call.
func (w *policyWatcher) takeRevoked() (map[string]bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.pending {
		return nil, false
	}

	w.pending = false
	w.applied++
	if lag := time.Since(w.pendingSince); lag > w.maxLag {
		w.maxLag = lag
	}

	snapshot := make(map[string]bool, len(w.revoked))
	for name, revoked := range w.revoked {
		snapshot[name] = revoked
	}

	return snapshot, true
}

func (w *policyWatcher) stats() (events int, applied int, maxLag time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.events, w.applied, w.maxLag
}

// applyPolicyVerdict updates the clients of a running job from a verdict, using
// the providers authorised at admission as the candidates. It returns a reason
// when the job must stop: the server is mandatory and at least one client must remain.
func applyPolicyVerdict(revoked map[string]bool, authorizedProviders map[string]string, clients map[string]string, helpers []string) string {
	for name := range authorizedProviders {
		if strings.EqualFold(name, "server") && revoked[strings.ToLower(name)] {
			return "the server is not authorized by policy"
		}
		if isHelper(helpers, name) && revoked[strings.ToLower(name)] {
			return fmt.Sprintf("the %s is not authorized by policy", name)
		}
	}

	for name, url := range authorizedProviders {
		if strings.EqualFold(name, "server") || isHelper(helpers, name) || url == "" {
			continue
		}

		if revoked[strings.ToLower(name)] {
			delete(clients, name)
		} else {
			clients[name] = url
		}
	}

	if len(clients) == 0 {
		return "no clients are authorized by policy"
	}

	return ""
}
