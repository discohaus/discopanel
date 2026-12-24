package mcconsole

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const (
	maxHelpLookupsPerRequest = 2
	maxExpandedPaths         = 512
	maxWildcardDepth         = 8
	maxComposeDepth          = 16
)

var safeHelpTokenRegex = regexp.MustCompile(`^[a-zA-Z0-9_:-]{1,64}$`)

// Node in a parsed vanilla help syntax tree
type VanillaToken struct {
	Children       []*VanillaToken
	Text           string
	isArgument     bool
	isOptional     bool
	redirectTarget string
	isWildcard     bool
}

// Base command with its parsed argument tree
type VanillaCommand struct {
	Text     string
	Children []*VanillaToken
	Aliases  []string
}

// Finds a command by name or alias
func findCommand(commands []*VanillaCommand, name string) *VanillaCommand {
	for _, cmd := range commands {
		if cmd.Text == name || slices.Contains(cmd.Aliases, name) {
			return cmd
		}
	}
	return nil
}

// Lazy completion engine for Brigadier help output
type VanillaEngine struct {
	Commands         []*VanillaCommand
	helpFunc         func(ctx context.Context, command string) (string, error)
	argumentMappings map[string]func() []MappedValue
	expandedPaths    map[string]bool
}

// Creates a vanilla completion engine
func NewVanillaEngine(commandProvider CommandProvider, playerListProvider PlayerListProvider) *VanillaEngine {
	return &VanillaEngine{
		helpFunc:         helpLookup(commandProvider),
		argumentMappings: vanillaArgumentMappings(playerListProvider),
		expandedPaths:    make(map[string]bool),
	}
}

// Maps argument names to their known values
func vanillaArgumentMappings(playerListProvider PlayerListProvider) map[string]func() []MappedValue {
	return map[string]func() []MappedValue{
		"gamemode": func() []MappedValue {
			return []MappedValue{
				{Text: "adventure"}, {Text: "survival"}, {Text: "creative"}, {Text: "spectator"},
			}
		},
		"targets": func() []MappedValue {
			var targets []MappedValue

			if playerListProvider != nil {
				players, err := playerListProvider.GetPlayers()
				if err == nil && len(players) > 0 {
					for _, p := range players {
						targets = append(targets, MappedValue{Text: p, IsPlayer: true})
					}
				}
			}
			for _, sel := range []string{"@a", "@e", "@n", "@s", "@p", "@r"} {
				targets = append(targets, MappedValue{Text: sel, IsPlayer: false})
			}

			return targets
		},
		"target": func() []MappedValue {
			var targets []MappedValue

			if playerListProvider != nil {
				players, err := playerListProvider.GetPlayers()
				if err == nil && len(players) > 0 {
					for _, p := range players {
						targets = append(targets, MappedValue{Text: p, IsPlayer: true})
					}
				}
			}
			for _, sel := range []string{"@a", "@e", "@s", "@p", "@r"} {
				targets = append(targets, MappedValue{Text: sel, IsPlayer: false})
			}

			return targets
		},
		"dimension": func() []MappedValue {
			return []MappedValue{
				{Text: "minecraft:overworld"}, {Text: "minecraft:the_nether"}, {Text: "minecraft:the_end"},
			}
		},
	}
}

func (e *VanillaEngine) EnsureCommandsLoaded(ctx context.Context) error {
	if len(e.Commands) == 0 {
		return e.LoadCommands(ctx)
	}
	return nil
}

func (e *VanillaEngine) LoadCommands(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.helpFunc == nil {
		return nil
	}
	rawHelp, err := e.helpFunc(ctx, "")
	if err != nil {
		return err
	}
	e.Commands = e.loadCommandsFromRawHelp(rawHelp)
	return nil
}

func (e *VanillaEngine) expandPath(ctx context.Context, path []string, remainingLookups *int) {
	if len(path) == 0 || (remainingLookups != nil && *remainingLookups <= 0) {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	for _, seg := range path {
		if !safeHelpTokenRegex.MatchString(seg) {
			return
		}
	}
	if e.expandedPaths == nil {
		e.expandedPaths = make(map[string]bool)
	}
	pathKey := strings.Join(path, " ")
	if e.expandedPaths[pathKey] {
		return
	}
	if len(e.expandedPaths) >= maxExpandedPaths {
		return
	}

	e.expandedPaths[pathKey] = true
	if e.helpFunc == nil {
		return
	}
	if remainingLookups != nil {
		*remainingLookups--
	}

	if ctx == nil {
		ctx = context.Background()
	}
	rawHelp, err := e.helpFunc(ctx, pathKey)
	if err != nil {
		if ctx.Err() != nil {
			delete(e.expandedPaths, pathKey)
		}
		return
	}
	if strings.TrimSpace(rawHelp) == "" {
		return
	}

	e.Commands = e.loadCommandsFromRawHelpWithQuery(rawHelp, path)
}

func (e *VanillaEngine) GetPredictions(ctx context.Context, command string) ([]*Token, error) {
	if err := validateHelpInput(command); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	remainingLookups := maxHelpLookupsPerRequest
	return e.getPredictions(ctx, command, &remainingLookups, 0)
}

func (e *VanillaEngine) getPredictions(ctx context.Context, command string, remainingLookups *int, depth int) ([]*Token, error) {
	if depth > maxWildcardDepth {
		return []*Token{}, nil
	}
	err := e.EnsureCommandsLoaded(ctx)
	if err != nil {
		return nil, err
	}

	tokens := strings.Split(command, " ")
	firstToken := tokens[0]
	remainingTokens := tokens[1:]

	if len(remainingTokens) == 0 {
		return e.baseCommandPredictions(firstToken), nil
	}

	targetCmd := findCommand(e.Commands, firstToken)
	if targetCmd == nil {
		return []*Token{}, nil
	}
	e.expandPath(ctx, []string{targetCmd.Text}, remainingLookups)

	currentNodes := targetCmd.Children
	path := []string{targetCmd.Text}

	for i, token := range remainingTokens {
		isLastToken := i == len(remainingTokens)-1

		hasWildcard := false
		for _, node := range currentNodes {
			if node.isWildcard || node.Text == "..." {
				hasWildcard = true
				break
			}
		}

		if hasWildcard {
			if isLastToken {
				return e.baseCommandPredictions(token), nil
			}
			// Delegates remaining tokens to the nested command
			return e.getPredictions(ctx, strings.Join(remainingTokens[i:], " "), remainingLookups, depth+1)
		}

		if len(currentNodes) == 0 {
			e.expandPath(ctx, path, remainingLookups)
			currentNodes = e.getNodesAtPath(path)
		}

		if isLastToken {
			predictions := make([]*Token, 0)
			for _, node := range currentNodes {
				if node.isArgument {
					hasMappedMatches := false

					if mappingFunc, exists := e.argumentMappings[node.Text]; exists {
						for _, mv := range mappingFunc() {
							if strings.HasPrefix(mv.Text, token) {
								hasMappedMatches = true
								predictions = append(predictions, &Token{
									Text:       mv.Text,
									IsArgument: true,
									IsOptional: node.isOptional,
									IsStatic:   true,
									IsPlayer:   mv.IsPlayer,
								})
							}
						}
					}

					if token == "" || strings.HasPrefix(node.Text, token) || hasMappedMatches {
						predictions = append(predictions, &Token{
							Text:       node.Text,
							IsArgument: node.isArgument,
							IsOptional: node.isOptional,
							IsStatic:   false,
						})
					}
				} else if strings.HasPrefix(node.Text, token) {
					predictions = append(predictions, &Token{
						Text:       node.Text,
						IsArgument: node.isArgument,
						IsOptional: node.isOptional,
					})
				}
			}

			sort.Slice(predictions, func(i, j int) bool {
				iIsStatic := predictions[i].IsStatic
				jIsStatic := predictions[j].IsStatic
				iIsArgument := predictions[i].IsArgument
				jIsArgument := predictions[j].IsArgument

				if iIsStatic != jIsStatic {
					return iIsStatic && !jIsStatic
				}
				if iIsArgument != jIsArgument {
					return !iIsArgument && jIsArgument
				}
				return predictions[i].Text < predictions[j].Text
			})

			return predictions, nil
		}

		var nextNodes []*VanillaToken
		seenNext := make(map[*VanillaToken]bool)
		var matchedNode *VanillaToken

		appendUnique := func(nodes []*VanillaToken) {
			for _, n := range nodes {
				if !seenNext[n] {
					seenNext[n] = true
					nextNodes = append(nextNodes, n)
				}
			}
		}

		for _, node := range currentNodes {
			if !node.isArgument && node.Text != token {
				continue
			}
			if node.redirectTarget != "" {
				if redirCmd := findCommand(e.Commands, node.redirectTarget); redirCmd != nil {
					appendUnique(redirCmd.Children)
					matchedNode = node
				}
			} else {
				appendUnique(node.Children)
				if matchedNode == nil || node.Text == token {
					matchedNode = node
				}
			}
		}

		if matchedNode == nil {
			return []*Token{}, nil
		}

		path = append(path, matchedNode.Text)
		currentNodes = nextNodes

		if len(currentNodes) == 0 {
			e.expandPath(ctx, path, remainingLookups)
			currentNodes = e.getNodesAtPath(path)
		}
	}

	return []*Token{}, nil
}

// Returns base commands and aliases matching prefix
func (e *VanillaEngine) baseCommandPredictions(prefix string) []*Token {
	predictions := make([]*Token, 0)
	for _, cmd := range e.Commands {
		if strings.HasPrefix(cmd.Text, prefix) {
			predictions = append(predictions, &Token{Text: cmd.Text})
		}
		for _, alias := range cmd.Aliases {
			if strings.HasPrefix(alias, prefix) {
				predictions = append(predictions, &Token{Text: alias})
			}
		}
	}
	sort.Slice(predictions, func(i, j int) bool {
		return predictions[i].Text < predictions[j].Text
	})
	return predictions
}

func (e *VanillaEngine) getNodesAtPath(path []string) []*VanillaToken {
	if len(path) == 0 {
		return nil
	}

	targetCmd := findCommand(e.Commands, path[0])
	if targetCmd == nil {
		return nil
	}

	currentNodes := targetCmd.Children
	for idx := 1; idx < len(path); idx++ {
		step := path[idx]
		var nextNodes []*VanillaToken
		for _, node := range currentNodes {
			if node.redirectTarget != "" {
				if redirCmd := findCommand(e.Commands, node.redirectTarget); redirCmd != nil {
					nextNodes = append(nextNodes, redirCmd.Children...)
				}
			} else if node.Text == step || node.isArgument {
				nextNodes = append(nextNodes, node.Children...)
			}
		}
		currentNodes = nextNodes
		if len(currentNodes) == 0 {
			break
		}
	}
	return currentNodes
}

func cleanHelpOutput(rawHelpString string) string {
	lines := strings.Split(rawHelpString, "\n")
	var cleanedLines []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if idx := strings.Index(trimmed, "> "); idx != -1 && strings.HasPrefix(trimmed, "RCON@") {
			trimmed = strings.TrimSpace(trimmed[idx+2:])
		}
		if trimmed != "" {
			cleanedLines = append(cleanedLines, trimmed)
		}
	}
	joined := strings.Join(cleanedLines, "")
	return strings.TrimSpace(StripMinecraftColors(joined))
}

func cleanTokenText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	for len(raw) > 1 && ((raw[0] == '<' && raw[len(raw)-1] == '>') || (raw[0] == '[' && raw[len(raw)-1] == ']') || (raw[0] == '(' && raw[len(raw)-1] == ')')) {
		raw = raw[1 : len(raw)-1]
	}
	return raw
}

func (e *VanillaEngine) loadCommandsFromRawHelp(rawHelpString string) []*VanillaCommand {
	return e.loadCommandsFromRawHelpWithQuery(rawHelpString, nil)
}

func (e *VanillaEngine) loadCommandsFromRawHelpWithQuery(rawHelpString string, queryPath []string) []*VanillaCommand {
	cleaned := cleanHelpOutput(rawHelpString)
	rawCommands := strings.Split(cleaned, "/")

	commands := e.Commands
	if commands == nil {
		commands = make([]*VanillaCommand, 0)
	}

	var aliases [][2]string

	for _, rawCommand := range rawCommands {
		normalizedRawCommand := strings.TrimSpace(rawCommand)
		if normalizedRawCommand == "" {
			continue
		}

		rawTokens := strings.Fields(normalizedRawCommand)
		if len(rawTokens) == 0 {
			continue
		}

		if len(rawTokens) >= 3 && rawTokens[1] == "->" {
			aliases = append(aliases, [2]string{rawTokens[0], rawTokens[2]})
			continue
		}

		redirectTarget := ""
		if len(rawTokens) >= 4 && rawTokens[len(rawTokens)-2] == "->" {
			redirectTarget = rawTokens[len(rawTokens)-1]
			rawTokens = rawTokens[:len(rawTokens)-2]
		}

		// Strips query path prefix and repeated schema parameters
		if len(queryPath) > 0 && len(rawTokens) >= len(queryPath) {
			matchesQuery := true
			for qIdx := 0; qIdx < len(queryPath); qIdx++ {
				if cleanTokenText(rawTokens[qIdx]) != queryPath[qIdx] {
					matchesQuery = false
					break
				}
			}

			if matchesQuery {
				remaining := rawTokens[len(queryPath):]
				// Drops leading tokens that repeat query path arguments
				for len(remaining) > 0 {
					tokClean := cleanTokenText(remaining[0])
					matchedQueryArg := false
					for _, qArg := range queryPath[1:] {
						if tokClean == qArg {
							matchedQueryArg = true
							break
						}
					}
					if matchedQueryArg {
						remaining = remaining[1:]
					} else {
						break
					}
				}
				// Treats a repeated last query token as fallback help
				if len(remaining) > 0 {
					lastQueryToken := queryPath[len(queryPath)-1]
					firstRemTokens := composeTokens(remaining[0], false, false)
					isFallback := false
					for _, t := range firstRemTokens {
						if t.Text == lastQueryToken {
							isFallback = true
							break
						}
					}
					if isFallback {
						remaining = nil
					}
				}

				rawTokens = append(slices.Clone(queryPath), remaining...)
			}
		}

		baseCmdText := rawTokens[0]
		cmd := findCommand(commands, baseCmdText)
		if cmd == nil {
			cmd = &VanillaCommand{
				Text:     baseCmdText,
				Children: make([]*VanillaToken, 0),
			}
			commands = append(commands, cmd)
		}

		if len(rawTokens) == 1 {
			continue
		}

		currentLevelNodes := []*VanillaToken(nil)

		for index := 1; index < len(rawTokens); index++ {
			rawToken := rawTokens[index]
			isWildcard := (rawToken == "...")
			tokens := composeTokens(rawToken, false, false)
			if len(tokens) == 0 {
				continue
			}

			for _, tok := range tokens {
				if isWildcard {
					tok.isWildcard = true
				}
				if index == len(rawTokens)-1 && redirectTarget != "" {
					tok.redirectTarget = redirectTarget
				}
			}

			if index == 1 {
				cmd.Children = mergeTokenList(cmd.Children, tokens)
				currentLevelNodes = findMatchingTokens(cmd.Children, tokens)
			} else {
				var nextLevel []*VanillaToken
				for _, parent := range currentLevelNodes {
					parent.Children = mergeTokenList(parent.Children, tokens)
					nextLevel = append(nextLevel, findMatchingTokens(parent.Children, tokens)...)
				}
				currentLevelNodes = nextLevel
			}
		}
	}

	// Attaches parsed aliases to their target commands
	for _, pair := range aliases {
		targetCmd := findCommand(commands, pair[1])
		if targetCmd == nil || targetCmd.Text == pair[0] || slices.Contains(targetCmd.Aliases, pair[0]) {
			continue
		}
		targetCmd.Aliases = append(targetCmd.Aliases, pair[0])
	}

	return commands
}

func mergeTokenList(existing []*VanillaToken, incoming []*VanillaToken) []*VanillaToken {
	result := existing
	for _, inc := range incoming {
		var matched *VanillaToken
		for _, ext := range result {
			if ext.Text == inc.Text {
				matched = ext
				break
			}
		}
		if matched != nil {
			if inc.redirectTarget != "" {
				matched.redirectTarget = inc.redirectTarget
			}
			if inc.isWildcard {
				matched.isWildcard = true
			}
		} else {
			result = append(result, inc)
		}
	}
	return result
}

func findMatchingTokens(haystack []*VanillaToken, query []*VanillaToken) []*VanillaToken {
	var matches []*VanillaToken
	for _, q := range query {
		for _, h := range haystack {
			if h.Text == q.Text {
				matches = append(matches, h)
			}
		}
	}
	return matches
}

// Expands a raw help token into alternatives
func composeTokens(rawToken string, isOptional bool, isArgument bool) []*VanillaToken {
	return composeTokensDepth(rawToken, isOptional, isArgument, 0)
}

func composeTokensDepth(rawToken string, isOptional bool, isArgument bool, depth int) []*VanillaToken {
	if rawToken == "" {
		return nil
	}
	if depth < maxComposeDepth && len(rawToken) >= 2 {
		open, closeChar := rawToken[0], rawToken[len(rawToken)-1]
		var inner string
		var nextOptional, nextArgument bool
		matched := false

		switch {
		case open == '(' && closeChar == ')':
			inner, nextOptional, nextArgument, matched = rawToken[1:len(rawToken)-1], isOptional, isArgument, true
		case open == '[' && closeChar == ']':
			inner, nextOptional, nextArgument, matched = rawToken[1:len(rawToken)-1], true, isArgument, true
		case open == '<' && closeChar == '>':
			inner, nextOptional, nextArgument, matched = rawToken[1:len(rawToken)-1], isOptional, true, true
		}

		if matched {
			if inner == "" {
				return nil
			}
			if strings.Contains(inner, "|") {
				tokens := make([]*VanillaToken, 0)
				for rawSubToken := range strings.SplitSeq(inner, "|") {
					tokens = append(tokens, composeTokensDepth(rawSubToken, nextOptional, nextArgument, depth+1)...)
				}
				return tokens
			}
			return composeTokensDepth(inner, nextOptional, nextArgument, depth+1)
		}
	}

	return []*VanillaToken{{
		Text:       rawToken,
		isOptional: isOptional,
		isArgument: isArgument,
	}}
}
