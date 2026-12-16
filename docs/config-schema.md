# Configuration JSON Schema

[`config.schema.json`](../config.schema.json) is a JSON Schema (Draft-07) for Pact's host configuration (`~/.config/pact/config.yaml` or `$XDG_CONFIG_HOME/pact/config.yaml`). It provides autocompletion, hover documentation, enum suggestions, and typo diagnostics in YAML and JSON editors.

## Editor setup

### `yaml-language-server` (VS Code, Neovim, Helix, Zed)

Add a modeline at the top of `config.yaml` pointing to either the repository's raw URL or a local Pact checkout:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/alexghr/pact/main/config.schema.json
```

```yaml
# yaml-language-server: $schema=/path/to/pact/config.schema.json
```

Alternatively, associate the schema by glob in your editor settings. For VS Code (`redhat.vscode-yaml`):

```json
{
  "yaml.schemas": {
    "https://raw.githubusercontent.com/alexghr/pact/main/config.schema.json": "**/pact/config.yaml"
  }
}
```

### Top-level `$schema` property (YAML or JSON)

Pact accepts and ignores a top-level `$schema` string key so JSON configs and YAML tools that read `$schema` directly work without breaking strict key checking:

```yaml
$schema: https://raw.githubusercontent.com/alexghr/pact/main/config.schema.json
defaultHarness: pi
```

```json
{
  "$schema": "https://raw.githubusercontent.com/alexghr/pact/main/config.schema.json",
  "defaultHarness": "pi"
}
```
