// Package cli resolves Pact CLI command and subcommand aliases to canonical names.
package cli

// ResolveCommand maps a top-level command or alias to its canonical name.
// Unknown values are returned unchanged so callers can distinguish flags
// from unrecognized commands.
func ResolveCommand(name string) string {
	var resolved string
	switch name {
	case "version", "v":
		resolved = "version"
	case "sessions", "s":
		resolved = "sessions"
	case "inbox", "i":
		resolved = "inbox"
	case "events", "e":
		resolved = "events"
	case "resume", "r":
		resolved = "resume"
	case "daemon", "d":
		resolved = "daemon"
	case "start":
		resolved = "start"
	case "attach", "a":
		resolved = "attach"
	case "setup":
		resolved = "setup"
	case "mcp", "m":
		resolved = "mcp"
	case "help", "h", "-help", "--help", "-h":
		resolved = "help"
	default:
		resolved = name
	}
	return resolved
}

// ResolveSubcommand maps a subcommand or alias under command to its canonical
// name. Unknown values are returned unchanged.
func ResolveSubcommand(command, name string) string {
	switch name {
	case "help", "h", "-help", "--help", "-h":
		return "help"
	}

	var resolved string
	switch command {
	case "sessions":
		switch name {
		case "list", "ls":
			resolved = "list"
		case "show", "sh":
			resolved = "show"
		default:
			resolved = name
		}
	case "inbox":
		switch name {
		case "add", "a":
			resolved = "add"
		case "list", "ls":
			resolved = "list"
		case "show", "sh":
			resolved = "show"
		case "dismiss", "d":
			resolved = "dismiss"
		default:
			resolved = name
		}
	case "events":
		switch name {
		case "publish", "p":
			resolved = "publish"
		case "triggers", "t":
			resolved = "triggers"
		default:
			resolved = name
		}
	case "mcp":
		switch name {
		case "login":
			resolved = "login"
		case "logout":
			resolved = "logout"
		case "status", "st":
			resolved = "status"
		default:
			resolved = name
		}
	default:
		resolved = name
	}
	return resolved
}
