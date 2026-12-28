package main

// Game rules on the game settings form. Minecraft 1.21.9 took "pvp" and
// "enable-command-block" out of server.properties and made them game rules,
// which live in the world. Only the running game can read or change them, so
// BasaltOS asks it through the console and believes only its answer.

import (
	"errors"
	"io"
	"regexp"
	"strconv"
	"time"
)

const ruleWait = 3 * time.Second

// Where the form's two game rules stand, as the page sees it.
const (
	rulesLive    = "live"    // read from the running game, and can be changed
	rulesOffline = "offline" // the server has to run first
	rulesUnknown = "unknown" // it runs, but didn't answer
)

func hasGameRules(version string) bool { return compareDotted(version, "1.21.9") >= 0 }

// commandBlockRule: every rule was renamed in 1.21.11.
func commandBlockRule(version string) string {
	if compareDotted(version, "1.21.11") >= 0 {
		return "command_blocks_work"
	}
	return "commandBlocksEnabled"
}

// The whole line is matched, so nobody can fake an answer in chat.
var ruleAnswer = regexp.MustCompile(`^\[[^\]]{0,40}\](?: \[[^\]]{0,80}\])*: Gamerule (?:minecraft:)?([A-Za-z_]{1,64}) is (?:currently|now) set to: (true|false)$`)

type ruleAsk struct {
	name   string
	answer chan bool
}

// takeRule picks the answer to a question of ours out of the server's output.
// It reports whether the line was that answer and should not be shown.
func (l *Live) takeRule(line string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rule == nil {
		return false
	}
	m := ruleAnswer.FindStringSubmatch(line)
	if m == nil || m[1] != l.rule.name {
		return false
	}
	l.rule.answer <- m[2] == "true" // has room for the one answer
	l.rule = nil
	return true
}

// gameRule asks the running game for a rule, or sets it when value isn't
// empty, and returns what the game says it is now.
func (l *Live) gameRule(name, value string) (bool, error) {
	l.ruleMu.Lock() // one question at a time
	defer l.ruleMu.Unlock()
	ask := &ruleAsk{name, make(chan bool, 1)}
	l.mu.Lock()
	if l.status != Running {
		l.mu.Unlock()
		return false, errors.New("The server isn't running.")
	}
	l.rule = ask
	stdin := l.stdin
	l.mu.Unlock()
	line := "gamerule " + name
	if value != "" {
		line += " " + value
	}
	// Not waited for: a stuck server may never read it.
	go func() { _, _ = io.WriteString(stdin, line+"\n") }()
	select {
	case v := <-ask.answer:
		return v, nil
	case <-time.After(ruleWait):
		l.mu.Lock()
		if l.rule == ask {
			l.rule = nil
		}
		l.mu.Unlock()
		return false, errors.New("The server didn't answer. Try again in a moment.")
	}
}

// readRules fills in the two switches from the running game.
func (l *Live) readRules(version string, g *GameSettings) {
	g.Rules = rulesOffline
	if l.state() != Running {
		return
	}
	g.Rules = rulesUnknown
	pvp, err := l.gameRule("pvp", "")
	if err != nil {
		return
	}
	commands, err := l.gameRule(commandBlockRule(version), "")
	if err != nil {
		return
	}
	g.PvP, g.Commands, g.Rules = pvp, commands, rulesLive
}

// setRules changes the ones that differ, as each change is told to every
// operator who is playing.
func (l *Live) setRules(version string, want GameSettings) error {
	for _, r := range []struct {
		name string
		on   bool
	}{{"pvp", want.PvP}, {commandBlockRule(version), want.Commands}} {
		now, err := l.gameRule(r.name, "")
		if err == nil && now != r.on {
			now, err = l.gameRule(r.name, strconv.FormatBool(r.on))
		}
		if err != nil {
			return err
		}
		if now != r.on {
			return errors.New("The game didn't take the change.")
		}
	}
	return nil
}
