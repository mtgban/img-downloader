package source_test

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mtgban/img-downloader/internal/source"
)

// workflowGames reads the game input's options from mirror.yml. A dispatch
// choice list is static YAML, so it cannot be built from Games; this is what
// keeps the two from drifting.
func workflowGames(t *testing.T) []string {
	t.Helper()
	f, err := os.Open("../../.github/workflows/mirror.yml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var games []string
	inGame, inOptions := false, false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case indent == 6 && trimmed == "game:":
			inGame = true
		case indent <= 6:
			inGame, inOptions = false, false
		case inGame && trimmed == "options:":
			inOptions = true
		case inOptions && strings.HasPrefix(trimmed, "- "):
			games = append(games, strings.TrimPrefix(trimmed, "- "))
		case inOptions:
			inOptions = false
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return games
}

func TestWorkflowOffersEveryGame(t *testing.T) {
	got := workflowGames(t)
	if len(got) == 0 {
		t.Fatal("found no game options in mirror.yml")
	}
	slices.Sort(got)
	var want []string
	for _, g := range source.Games() {
		want = append(want, string(g))
	}
	if !slices.Equal(got, want) {
		t.Errorf("mirror.yml offers games %v, mtgmatcher registers %v; update the game input's options", got, want)
	}
}
