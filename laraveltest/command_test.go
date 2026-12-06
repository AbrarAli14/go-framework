package laraveltest_test

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"syscall"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/laraveltest"
)

type createUser struct {
	admin bool
}

func (*createUser) Name() string        { return "user:create" }
func (*createUser) Description() string { return "Create a user" }

func (u *createUser) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&u.admin, "admin", false, "Make the user an administrator")
}

func (u *createUser) Run(ctx context.Context, c *console.Console) error {
	name, err := c.Ask(ctx, "What is the user's name?", console.Required())
	if err != nil {
		return err
	}
	confirmed, err := c.Confirm(ctx, "Create the user?", true)
	if err != nil {
		return err
	}
	if !confirmed {
		c.Warn("Cancelled.")

		return console.Exit(3)
	}

	c.Linef("%s (admin: %t) in %s", name, u.admin, config.From(ctx).App.Env)
	c.Success("User created.")

	return nil
}

func commandClient(t *testing.T) *laraveltest.Client {
	return laraveltest.New(t, laravel.Options{Commands: []laravel.Command{&createUser{}}})
}

func TestACommandRunsWithScriptedAnswers(t *testing.T) {
	client := commandClient(t)

	client.Command("user:create --admin",
		laraveltest.Answer("What is the user's name?", "Taylor"),
		laraveltest.Answer("Create the user?", "yes"),
	).
		AssertSuccessful().
		AssertOutputContains("Taylor (admin: true) in testing").
		AssertErrorOutputContains("User created.")

	client.Command("user:create",
		laraveltest.Answer("What is the user's name?", "Taylor"),
		laraveltest.Answer("Create the user?", "n"),
	).
		AssertExitCode(3).
		AssertErrorOutputContains("Cancelled.")
}

type pickRoles struct{}

func (pickRoles) Name() string        { return "roles:pick" }
func (pickRoles) Description() string { return "Pick roles" }

func (pickRoles) Run(ctx context.Context, c *console.Console) error {
	roles, err := c.MultiChoice(ctx, "Which roles?", []string{"admin", "editor", "viewer"})
	if err != nil {
		return err
	}
	c.Line(strings.Join(roles, "+"))

	return nil
}

func TestAnsweringAMenuShowsOnlyWhatTheCommandPrints(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Commands: []laravel.Command{pickRoles{}}})

	client.Command("roles:pick", laraveltest.Answer("Which roles?", "viewer, admin")).
		AssertSuccessful().
		AssertOutputContains("admin+viewer").
		AssertErrorOutputMissing("editor")
}

func TestACommandWithoutAnswersTakesThePromptsDefaults(t *testing.T) {
	result := commandClient(t).Command("user:create")

	result.AssertFailed().AssertExitCode(1)
	if result.Err == nil || !strings.Contains(result.Err.Error(), "What is the user's name?") {
		t.Errorf("user:create returned %v, want the prompt without a default to fail", result.Err)
	}
}

func TestAMistakeOnTheCommandLineExitsWithStatus2(t *testing.T) {
	commandClient(t).Command("user:create --admn").AssertExitCode(2)
	commandClient(t).CommandArgs([]string{"user:create", "--admin=maybe"}).AssertExitCode(2)
}

type sendDigest struct{}

func (sendDigest) Name() string        { return "digest:send" }
func (sendDigest) Description() string { return "Send the weekly digest" }

func (sendDigest) Run(ctx context.Context, c *console.Console) error {
	c.Info("Sending the digest...")

	return errors.New("the mail server refused the digest")
}

func TestACommandsErrorIsPrintedOnStandardErrorAsItIsWhenItRuns(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Commands: []laravel.Command{sendDigest{}, &createUser{}}})

	client.Command("digest:send").
		AssertExitCode(1).
		AssertErrorOutputContains("Sending the digest...").
		AssertOutputMissing("the mail server refused the digest").
		AssertErrorOutputContains("the mail server refused the digest")

	cancelled := client.Command("user:create", laraveltest.Answer("What is the user's name?", "Taylor"), laraveltest.Answer("Create the user?", "no")).
		AssertExitCode(3)
	if got := strings.TrimSpace(cancelled.Stderr); !strings.HasSuffix(got, "Cancelled.") {
		t.Errorf("a command that exits with console.Exit printed %q on standard error, want only its own warning", cancelled.Stderr)
	}
}

func TestAnswersThatDontMatchTheQuestionsFailTheTest(t *testing.T) {
	for _, test := range []struct {
		name    string
		answers []laraveltest.CommandOption
		want    string
	}{
		{
			"another question",
			[]laraveltest.CommandOption{laraveltest.Answer("Create the user?", "yes")},
			`the command asked "What is the user's name?", but the test's next answer is to "Create the user?"`,
		},
		{
			"an answer left over",
			[]laraveltest.CommandOption{
				laraveltest.Answer("What is the user's name?", "Taylor"),
				laraveltest.Answer("Create the user?", "yes"),
				laraveltest.Answer("Send a welcome email?", "yes"),
			},
			`the command didn't ask "Send a welcome email?"`,
		},
		{
			"too few answers",
			[]laraveltest.CommandOption{laraveltest.Answer("What is the user's name?", "Taylor")},
			`the command asked "Create the user?", which the test doesn't answer`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			failing := &recorder{TB: t}
			client := laraveltest.New(failing, laravel.Options{Commands: []laravel.Command{&createUser{}}})

			client.Command("user:create", test.answers...)

			if !strings.Contains(strings.Join(failing.failures, "\n"), test.want) {
				t.Errorf("the test recorded %q, want a failure containing %q", failing.failures, test.want)
			}
		})
	}
}

func TestCommandSplitsTheLineAsAShellWould(t *testing.T) {
	commandClient(t).Command(`user:create --admin`,
		laraveltest.Answer("What is the user's name?", "Taylor Otwell"),
		laraveltest.Answer("Create the user?", "y"),
	).AssertOutputContains("Taylor Otwell (admin: true)")

	commandClient(t).Command(`help "user:create"`).AssertSuccessful().AssertOutputContains("Make the user an administrator")
}

type watchFeeds struct{}

func (watchFeeds) Name() string         { return "feeds:watch" }
func (watchFeeds) Description() string  { return "Refresh feeds until stopped" }
func (watchFeeds) Signals() []os.Signal { return []os.Signal{os.Interrupt} }

func (watchFeeds) Run(ctx context.Context, c *console.Console) error {
	select {
	case sig := <-c.Signals:
		c.Infof("Stopped on %v.", sig)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestASignalReachesACommandThatTrapsIt(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Commands: []laravel.Command{watchFeeds{}, &createUser{}}})

	client.Command("feeds:watch", laraveltest.Signal(os.Interrupt)).
		AssertSuccessful().
		AssertErrorOutputContains("Stopped on interrupt.").
		AssertOutputMissing("Stopped")

	failing := &recorder{TB: t}
	laraveltest.New(failing, laravel.Options{Commands: []laravel.Command{&createUser{}}}).
		Command("user:create --admin", laraveltest.Signal(syscall.SIGHUP),
			laraveltest.Answer("What is the user's name?", "Taylor"),
			laraveltest.Answer("Create the user?", "yes"),
		)
	if want := "the command didn't receive the signal hangup"; !strings.Contains(strings.Join(failing.failures, "\n"), want) {
		t.Errorf("the test recorded %q, want %q", failing.failures, want)
	}
}

func TestOutputMissingAssertions(t *testing.T) {
	quiet := laraveltest.New(t, laravel.Options{Commands: []laravel.Command{&createUser{}}})
	quiet.Command("user:create -q",
		laraveltest.Answer("What is the user's name?", "Taylor"),
		laraveltest.Answer("Create the user?", "yes"),
	).AssertNoOutput().AssertOutputMissing("Taylor").AssertOutputMissing("User created.")

	for _, test := range []struct {
		name    string
		confirm string
		assert  func(r *laraveltest.CommandResult)
		want    string
	}{
		{"output", "yes", func(r *laraveltest.CommandResult) { r.AssertOutputMissing("Taylor") }, `the command's output contains "Taylor"`},
		{"warnings", "no", func(r *laraveltest.CommandResult) { r.AssertErrorOutputMissing("Cancelled") }, `the command's messages contain "Cancelled"`},
		{"anything", "yes", func(r *laraveltest.CommandResult) { r.AssertNoOutput() }, "the command printed output, want none"},
	} {
		t.Run(test.name, func(t *testing.T) {
			failing := &recorder{TB: t}
			result := laraveltest.New(failing, laravel.Options{Commands: []laravel.Command{&createUser{}}}).
				Command("user:create",
					laraveltest.Answer("What is the user's name?", "Taylor"),
					laraveltest.Answer("Create the user?", test.confirm),
				)
			test.assert(result)
			if !strings.Contains(strings.Join(failing.failures, "\n"), test.want) {
				t.Errorf("the test recorded %q, want %q", failing.failures, test.want)
			}
		})
	}
}

func TestAnOutputAssertionNamesTheStreamThatHasTheText(t *testing.T) {
	failing := &recorder{TB: t}
	client := laraveltest.New(failing, laravel.Options{Commands: []laravel.Command{&createUser{}}})

	// "User created." is a message, on standard error, and the user's line
	// is a result, on standard output. Each is asserted on the wrong stream.
	client.Command("user:create", laraveltest.Answer("What is the user's name?", "Taylor"), laraveltest.Answer("Create the user?", "yes")).
		AssertOutputContains("User created.").
		AssertErrorOutputContains("Taylor (admin: false)").
		AssertOutputContains("Not printed")

	want := []string{"check them with AssertErrorOutputContains", "check it with AssertOutputContains", ""}
	if len(failing.failures) != len(want) {
		t.Fatalf("%d assertions failed, want %d: %q", len(failing.failures), len(want), failing.failures)
	}
	for i, hint := range want {
		if hint == "" && strings.Contains(failing.failures[i], "check") || !strings.Contains(failing.failures[i], hint) {
			t.Errorf("failure %d is %q, want the hint %q", i, failing.failures[i], hint)
		}
	}
}
