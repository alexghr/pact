package cli

import "flag"

// AliasFlag registers alias as an alias for an existing flag named long.
// Both flags share the same underlying value so non-empty defaults are
// preserved and validation callbacks run identically.
func AliasFlag(flags *flag.FlagSet, long, alias string) {
	orig := flags.Lookup(long)
	if orig == nil {
		panic("cli: unknown flag --" + long)
	}
	if alias == "h" || alias == "help" {
		panic("cli: reserved help flag -" + alias)
	}
	if flags.Lookup(alias) != nil {
		panic("cli: duplicate flag -" + alias)
	}
	flags.Var(orig.Value, alias, "Alias for --"+long)
}
