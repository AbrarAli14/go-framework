package terminal

import "testing"

func TestATableWrapsAllButItsFirstColumnToTheWidth(t *testing.T) {
	headers := []string{"Task", "Schedule", "Command"}
	rows := [][]string{
		{"reports:generate", "0 6 * * *", "app reports:generate --format=pdf --to=finance"},
		{"prune", "* * * * *", "app prune"},
	}

	// At 50 columns, Task (16) and Schedule (9) fit with their gaps (4), so
	// Command gets the 21 columns left and wraps between words.
	want := "" +
		"Task              Schedule   Command\n" +
		"reports:generate  0 6 * * *  app reports:generate\n" +
		"                             --format=pdf\n" +
		"                             --to=finance\n" +
		"prune             * * * * *  app prune\n"
	if got := Table(headers, rows, Plain, 50); got != want {
		t.Errorf("the table at 50 columns is:\n%s\nwant:\n%s", got, want)
	}

	// Narrower than the first column, the table keeps the first column
	// whole and gives each other column the narrowest width. A word longer
	// than its column fills what the line has left.
	want = "" +
		"Task              Schedule  Command\n" +
		"reports:generate  0 6 * *   app repo\n" +
		"                  *         rts:gene\n" +
		"                            rate --f\n" +
		"                            ormat=pd\n" +
		"                            f --to=f\n" +
		"                            inance\n"
	if got := Table(headers, rows[:1], Plain, 20); got != want {
		t.Errorf("the table at 20 columns is:\n%s\nwant:\n%s", got, want)
	}

	if got := Table(headers, rows, Plain, 0); got != "Task              Schedule   Command\n"+
		"reports:generate  0 6 * * *  app reports:generate --format=pdf --to=finance\n"+
		"prune             * * * * *  app prune\n" {
		t.Errorf("the table off a terminal wrapped:\n%s", got)
	}
}

func TestABoxedTableKeepsPaintedCellsWhole(t *testing.T) {
	rows := [][]string{{Success.Paint("Completed", RGB), "the import finished after reading every row"}}
	want := "" +
		"┌───────────┬──────────────────┐\n" +
		"│ Status    ┆ Note             │\n" +
		"╞═══════════╪══════════════════╡\n" +
		"│ \x1b[38;2;0;212;146mCompleted\x1b[0m ┆ the import       │\n" +
		"│           ┆ finished after   │\n" +
		"│           ┆ reading every    │\n" +
		"│           ┆ row              │\n" +
		"└───────────┴──────────────────┘\n"
	if got := Boxed([]string{"Status", "Note"}, rows, 32); got != want {
		t.Errorf("the boxed table is:\n%s\nwant:\n%s", got, want)
	}
}

func TestTablesHandleEmptyHeadersAndJaggedRows(t *testing.T) {
	if got := Table(nil, nil, Plain, 0); got != "" {
		t.Errorf("Table(nil, nil) = %q, want empty", got)
	}
	if got := Boxed(nil, nil, 0); got != "" {
		t.Errorf("Boxed(nil, nil) = %q, want empty", got)
	}

	wantTable := "A  B\n1\n2  3\n"
	if got := Table([]string{"A", "B"}, [][]string{{"1"}, {"2", "3", "4"}}, Plain, 0); got != wantTable {
		t.Errorf("Table with jagged rows:\n%s\nwant:\n%s", got, wantTable)
	}

	wantBoxed := "" +
		"┌───┬───┐\n" +
		"│ A ┆ B │\n" +
		"╞═══╪═══╡\n" +
		"│ 1 ┆   │\n" +
		"│ 2 ┆ 3 │\n" +
		"└───┴───┘\n"
	if got := Boxed([]string{"A", "B"}, [][]string{{"1"}, {"2", "3", "4"}}, 0); got != wantBoxed {
		t.Errorf("Boxed with jagged rows:\n%s\nwant:\n%s", got, wantBoxed)
	}
}
