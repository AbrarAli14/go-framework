package laravel

import (
	"context"

	"go.laravel.com/internal/scope"
	"go.laravel.com/queue"
	"go.laravel.com/slack"
)

// queueSlackAction dispatches a job that runs a Slack action, encrypted
// with the application key, since its interaction holds the reply's URL.
func (a *App) queueSlackAction(ctx context.Context, action slack.QueuedAction) error {
	sealed, err := a.seal(action.Data)
	if err != nil {
		return err
	}

	return a.dispatchDelivery(ctx, "", "", 0, runSlackAction{Action: action.Action, Payload: sealed, Options: action.Options})
}

// runSlackAction is the job that runs the action behind a Slack button or
// menu. Action names the action in the clear, so a failed job shows which
// it was, while the interaction stays encrypted. Options are the action's
// own job options.
type runSlackAction struct {
	Action  string        `json:"action"`
	Payload string        `json:"payload"`
	Options queue.Options `json:"options,omitzero"`
}

func (runSlackAction) JobName() string { return "laravel.slack.action" }

func (j runSlackAction) JobOptions() queue.Options { return j.Options }

func (j runSlackAction) Handle(ctx context.Context) error {
	data, err := openDelivery(ctx, j.Payload)
	if err != nil {
		return err
	}
	bot := scope.Get[interface{ Slack() *slack.Bot }](ctx, "laravel.runSlackAction").Slack()

	return settle(bot.Run(ctx, j.Action, data))
}
