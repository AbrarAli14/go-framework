package lottery_test

import (
	"context"
	"slices"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/laraveltest"
	"go.laravel.com/lottery"
)

func draws(ctx context.Context, odds lottery.Lottery, n int) int {
	wins := 0
	for range n {
		if odds.Draw(ctx) {
			wins++
		}
	}

	return wins
}

func TestOddsDecideHowOftenADrawWins(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name        string
		odds        lottery.Lottery
		least, most int
	}{
		{"no wins", lottery.Odds(0, 10), 0, 0},
		{"out of none", lottery.Odds(1, 0), 0, 0},
		{"every win", lottery.Odds(10, 10), 1000, 1000},
		{"more wins than draws", lottery.Odds(3, 2), 1000, 1000},
		{"1 in 2", lottery.Odds(1, 2), 400, 600},
		{"1 in 100", lottery.Odds(1, 100), 1, 40},
	} {
		if wins := draws(ctx, test.odds, 1000); wins < test.least || wins > test.most {
			t.Errorf("%s won %d of 1000 draws, want %d to %d", test.name, wins, test.least, test.most)
		}
	}
}

func TestATestDecidesItsApplicationsDraws(t *testing.T) {
	odds := lottery.Odds(1, 1_000_000)
	won := laraveltest.New(t, laravel.Options{}, laraveltest.Lottery(lottery.AlwaysWin)).Context()
	lost := laraveltest.New(t, laravel.Options{}, laraveltest.Lottery(lottery.AlwaysLose)).Context()

	if wins := draws(won, odds, 100); wins != 100 {
		t.Errorf("AlwaysWin won %d of 100 draws, want 100", wins)
	}
	if wins := draws(lost, lottery.Odds(1, 1), 100); wins != 0 {
		t.Errorf("AlwaysLose won %d of 100 sure draws, want 0", wins)
	}

	fixed := laraveltest.New(t, laravel.Options{}, laraveltest.Lottery(lottery.Fix(false, true, true))).Context()
	got := []bool{lottery.Odds(1, 1).Draw(fixed), odds.Draw(fixed), odds.Draw(fixed), lottery.Odds(1, 1).Draw(fixed), odds.Draw(fixed)}
	want := []bool{false, true, true, true, false}
	if !slices.Equal(got, want) {
		t.Errorf("Fix(false, true, true) then chance gave %v, want %v", got, want)
	}
}
