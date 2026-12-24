package mcconsole

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Page counter in a Bukkit help header
var paperHelpPageRegex = regexp.MustCompile(`(?m)^-+\s*Help:\s*.*\((\d+)\/(\d+)\)`)

// Namespace headings in the Bukkit help index
var paperHelpNamespaceRegex = regexp.MustCompile(`(?m)^\s*([a-zA-Z0-9][a-zA-Z0-9_\-]*):`)

// Slash commands listed on a Bukkit help page
var paperHelpCommandRegex = regexp.MustCompile(`(?m)^\s*/([^\s:]+(?::[^\s:]+)*):`)

// Alias entries listed under the Bukkit Aliases topic
var paperHelpAliasRegex = regexp.MustCompile(`(?m)^\s*/([^\s:]+(?::[^\s:]+)*):\s*Alias for\s+/(\S+)`)

const (
	// Bukkit help topic listing command aliases
	paperAliasesTopic      = "Aliases"
	maxPaperHelpPages      = 50
	maxPaperHelpNamespaces = 50
	paperLoadTimeout       = 15 * time.Second
)

// Command parsed from Bukkit help pages
type PaperCommand struct {
	Name    string
	Aliases []string
}

// Predicts commands from paginated Bukkit help output
type PaperEngine struct {
	Commands []*PaperCommand
	helpFunc func(ctx context.Context, command string) (string, error)
}

// Creates a Paper completion engine
func NewPaperEngine(commandProvider CommandProvider) *PaperEngine {
	return &PaperEngine{
		helpFunc: helpLookup(commandProvider),
	}
}

func (e *PaperEngine) GetPredictions(ctx context.Context, command string) ([]*Token, error) {
	if err := validateHelpInput(command); err != nil {
		return nil, err
	}
	if err := e.EnsureCommandsLoaded(ctx); err != nil {
		return nil, err
	}
	predictions := make([]*Token, 0, len(e.Commands))
	for _, cmd := range e.Commands {
		if strings.HasPrefix(cmd.Name, command) {
			predictions = append(predictions, &Token{Text: cmd.Name})
		}
		for _, alias := range cmd.Aliases {
			if strings.HasPrefix(alias, command) {
				predictions = append(predictions, &Token{Text: alias})
			}
		}
	}
	sort.Slice(predictions, func(i, j int) bool {
		return predictions[i].Text < predictions[j].Text
	})
	return predictions, nil
}

func (e *PaperEngine) EnsureCommandsLoaded(ctx context.Context) error {
	if len(e.Commands) == 0 {
		return e.LoadCommands(ctx)
	}
	return nil
}

// Loads index commands, namespace topics, and aliases
func (e *PaperEngine) LoadCommands(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	loadCtx, cancel := context.WithTimeout(ctx, paperLoadTimeout)
	defer cancel()

	indexPages, err := e.helpPages(loadCtx, "")
	if err != nil {
		return err
	}

	byName := make(map[string]*PaperCommand)
	commands := make([]*PaperCommand, 0)
	add := func(name string) {
		if _, ok := byName[name]; ok {
			return
		}
		cmd := &PaperCommand{Name: name}
		byName[name] = cmd
		commands = append(commands, cmd)
	}

	seenNS := make(map[string]bool)
	var namespaces []string
	hasAliases := false
	for _, page := range indexPages {
		for _, ns := range parseHelpNamespaces(page) {
			if ns == paperAliasesTopic {
				hasAliases = true
				continue
			}
			if !seenNS[ns] && len(namespaces) < maxPaperHelpNamespaces {
				seenNS[ns] = true
				namespaces = append(namespaces, ns)
			}
		}
		for _, name := range parseHelpCommands(page) {
			add(name)
		}
	}

	for _, namespace := range namespaces {
		if err := loadCtx.Err(); err != nil {
			return err
		}
		pages, err := e.helpPages(loadCtx, namespace)
		if err != nil {
			return err
		}
		for _, page := range pages {
			for _, name := range parseHelpCommands(page) {
				add(name)
			}
		}
	}

	if hasAliases {
		if err := loadCtx.Err(); err != nil {
			return err
		}
		pages, err := e.helpPages(loadCtx, paperAliasesTopic)
		if err != nil {
			return err
		}
		for _, page := range pages {
			for _, pair := range parseHelpAliases(page) {
				cmd, ok := byName[pair[1]]
				if ok && !slices.Contains(cmd.Aliases, pair[0]) {
					cmd.Aliases = append(cmd.Aliases, pair[0])
				}
			}
		}
	}

	e.Commands = commands
	return nil
}

// Fetches bounded pages for a help topic
func (e *PaperEngine) helpPages(ctx context.Context, topic string) ([]string, error) {
	first, err := e.helpPage(ctx, topic, 1)
	if err != nil {
		return nil, err
	}
	pages := []string{first}
	total := 1
	if match := paperHelpPageRegex.FindStringSubmatch(first); len(match) == 3 {
		if parsed, parseErr := strconv.Atoi(match[2]); parseErr == nil && parsed > 1 {
			total = min(parsed, maxPaperHelpPages)
		}
	}
	for page := 2; page <= total; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, err := e.helpPage(ctx, topic, page)
		if err != nil {
			return nil, err
		}
		pages = append(pages, text)
	}
	return pages, nil
}

// Fetches one help page and strips color codes
func (e *PaperEngine) helpPage(ctx context.Context, topic string, page int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if e.helpFunc == nil {
		return "", errors.New("help lookup is not configured")
	}
	query := topic
	if page > 1 {
		query = strings.TrimSpace(topic + " " + strconv.Itoa(page))
	}
	raw, err := e.helpFunc(ctx, query)
	if err != nil {
		return "", err
	}
	return StripMinecraftColors(strings.TrimSpace(raw)), nil
}

func parseHelpNamespaces(page string) []string {
	matches := paperHelpNamespaceRegex.FindAllStringSubmatch(page, -1)
	results := make([]string, 0, len(matches))
	for _, match := range matches {
		results = append(results, match[1])
	}
	return results
}

func parseHelpCommands(page string) []string {
	matches := paperHelpCommandRegex.FindAllStringSubmatch(page, -1)
	results := make([]string, 0, len(matches))
	for _, match := range matches {
		results = append(results, match[1])
	}
	return results
}

// Parses alias and target command pairs
func parseHelpAliases(page string) [][2]string {
	matches := paperHelpAliasRegex.FindAllStringSubmatch(page, -1)
	pairs := make([][2]string, 0, len(matches))
	for _, match := range matches {
		pairs = append(pairs, [2]string{match[1], match[2]})
	}
	return pairs
}
