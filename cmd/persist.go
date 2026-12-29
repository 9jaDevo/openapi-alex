package cmd

import (
	"fmt"
	"time"

	"github.com/openapi/openapi-alex/agent"
	"github.com/openapi/openapi-alex/config"
	"github.com/openapi/openapi-alex/openapi"
	"github.com/openapi/openapi-alex/session"
)

// persister saves the conversation of a project after every run, so that
// "alex --continue" can go on with it.
type persister struct{ cwd, path string }

func newPersister(env openapi.Env, cwd string) *persister {
	key := cwd
	if env != openapi.Production {
		key += "\x00" + string(env)
	}
	return &persister{cwd: cwd, path: session.Path(config.SessionDir(), key)}
}

func (p *persister) save(ag *agent.Agent) error {
	msgs := ag.Messages()
	if len(msgs) == 0 {
		return nil
	}
	snap := &session.Snapshot{CWD: p.cwd, Provider: ag.ProviderName(), Model: ag.ModelName(), SavedAt: time.Now(), Messages: msgs}
	return snap.Save(p.path)
}

func (p *persister) resume(ag *agent.Agent) (*session.Snapshot, error) {
	snap, err := session.LoadSnapshot(p.path)
	if err != nil {
		return nil, err
	}
	ag.Restore(snap.Messages)
	return snap, nil
}

func (t *TUI) saveSession() {
	if err := t.persist.save(t.ag); err != nil {
		t.event("fail", "could not save the session: "+err.Error())
	}
}

// resume puts back this project's last conversation.
func (t *TUI) resume() {
	snap, err := t.persist.resume(t.ag)
	if err != nil {
		t.event("info", "no saved conversation for this directory")
		return
	}
	t.event("info", fmt.Sprintf("resumed %s from %s · the next request sends the whole conversation again", plural(len(snap.Messages), "message"), snap.SavedAt.Format("2006-01-02 15:04")))
}
