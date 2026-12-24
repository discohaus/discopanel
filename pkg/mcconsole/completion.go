package mcconsole

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Returned when a command contains control characters
var ErrInvalidCommand = errors.New("command contains invalid control characters")

// Runs one console command and returns its output
type CommandProvider interface {
	Execute(ctx context.Context, command string) (string, error)
}

// Returns currently online player names
type PlayerListProvider interface {
	GetPlayers() ([]string, error)
}

// Adapts a plain function into a CommandProvider
type CommandFunc func(ctx context.Context, command string) (string, error)

func (f CommandFunc) Execute(ctx context.Context, command string) (string, error) {
	return f(ctx, command)
}

// Adapts a plain function into a PlayerListProvider
type PlayerListFunc func() ([]string, error)

func (f PlayerListFunc) GetPlayers() ([]string, error) {
	return f()
}

// Known argument value for command completion
type MappedValue struct {
	Text     string
	IsPlayer bool
}

// Single command completion suggestion
type Token struct {
	Text       string
	IsOptional bool
	IsArgument bool
	IsStatic   bool
	IsPlayer   bool
}

// Converts completion tokens to protobuf
func ProtoTokens(tokens []*Token) []*v1.CommandToken {
	out := make([]*v1.CommandToken, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, &v1.CommandToken{
			Text:       t.Text,
			IsOptional: t.IsOptional,
			IsArgument: t.IsArgument,
			IsStatic:   t.IsStatic,
			IsPlayer:   t.IsPlayer,
		})
	}
	return out
}

// Predicts console commands from server help output
type CompletionEngine interface {
	GetPredictions(ctx context.Context, command string) ([]*Token, error)
}

// Help output format used by a server
type HelpSyntax int

const (
	HelpSyntaxUnknown HelpSyntax = iota
	// Brigadier help from Minecraft 1.13 and newer
	HelpSyntaxVanilla
	// Paginated Bukkit help printed by Paper forks
	HelpSyntaxBukkit
)

// Minimum Minecraft version with Brigadier help output
const VanillaHelpMinVersion = "1.13"

// Returns help syntax for a mod loader
func HelpSyntaxFor(loader v1.ModLoader) HelpSyntax {
	switch loader {
	case v1.ModLoader_MOD_LOADER_VANILLA,
		v1.ModLoader_MOD_LOADER_FORGE,
		v1.ModLoader_MOD_LOADER_NEOFORGE,
		v1.ModLoader_MOD_LOADER_FABRIC,
		v1.ModLoader_MOD_LOADER_QUILT:
		return HelpSyntaxVanilla
	case v1.ModLoader_MOD_LOADER_PAPER,
		v1.ModLoader_MOD_LOADER_PURPUR,
		v1.ModLoader_MOD_LOADER_FOLIA:
		return HelpSyntaxBukkit
	default:
		return HelpSyntaxUnknown
	}
}

// Creates a completion engine for a mod loader
func NewCompletionEngine(loader v1.ModLoader, commands CommandProvider, players PlayerListProvider) (CompletionEngine, error) {
	switch HelpSyntaxFor(loader) {
	case HelpSyntaxVanilla:
		return NewVanillaEngine(commands, players), nil
	case HelpSyntaxBukkit:
		return NewPaperEngine(commands), nil
	default:
		return nil, fmt.Errorf("unsupported mod loader: %v", loader)
	}
}

// Rejects commands containing newline or null bytes
func validateHelpInput(command string) error {
	if strings.ContainsAny(command, "\r\n\x00") {
		return ErrInvalidCommand
	}
	return nil
}

// Builds a help query function from a provider
func helpLookup(commandProvider CommandProvider) func(ctx context.Context, command string) (string, error) {
	return func(ctx context.Context, command string) (string, error) {
		if err := validateHelpInput(command); err != nil {
			return "", err
		}
		if commandProvider == nil {
			return "", errors.New("command provider is required")
		}
		if command == "" {
			return commandProvider.Execute(ctx, "help")
		}
		return commandProvider.Execute(ctx, "help "+command)
	}
}
