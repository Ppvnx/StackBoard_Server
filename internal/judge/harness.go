package judge

import (
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/codex"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/cursor"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/opencode"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/pi"
)

// The codex, agy, pi and cursor transcript formats are their harness packages' (lib/codex.ts, agy.ts,
// pi.ts — golden-tested there; harness/cursor); the judge only adapts their exchanges to its own type.

func codexExchange(path string) *Exchange { return fromCodex(codex.ExtractExchange(path)) }

func remoteCodexExchange(host, path string) *Exchange {
	if ReadRemoteTail == nil {
		return nil
	}
	text, ok := ReadRemoteTail(host, path, codex.TailBytes)
	if !ok {
		return nil
	}
	return fromCodex(codex.ExchangeFromRemoteTail(text))
}

func findCodexTranscript(cwd string) string { return codex.FindTranscript(cwd) }

func agyExchange(path string) *Exchange {
	if ex := agy.ExtractExchange(path); ex != nil {
		return &Exchange{User: ex.User, Assistant: ex.Assistant}
	}
	return nil
}

func findAgyTranscript(cwd string) string { return agy.FindTranscript(cwd) }

func piExchange(path string) *Exchange {
	if ex := pi.ExtractExchange(path); ex != nil {
		return &Exchange{User: ex.User, Assistant: ex.Assistant}
	}
	return nil
}

func findPiTranscript(cwd string) string { return pi.FindTranscript(cwd) }

func cursorExchange(path string) *Exchange {
	if ex := cursor.ExtractExchange(path); ex != nil {
		return &Exchange{User: ex.User, Assistant: ex.Assistant}
	}
	return nil
}

func findCursorTranscript(cwd string) string { return cursor.FindTranscript(cwd) }

func opencodeExchange(id string) *Exchange {
	if ex := opencode.ExtractExchange(id); ex != nil {
		return &Exchange{User: ex.User, Assistant: ex.Assistant}
	}
	return nil
}

func fromCodex(ex *codex.Exchange) *Exchange {
	if ex == nil {
		return nil
	}
	return &Exchange{User: ex.User, Assistant: ex.Assistant}
}
