package entrypoint

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Marketplace plugins for antigravity.
//
// agy installs a claude-code plugin from a directory, and some of what it makes
// of one is not what the plugin meant: an agent whose tools are listed in
// claude-code's names can hang the turn; a hook is run with a different payload
// and its refusal, exit 2, is ignored; a server's ${VAR} headers are sent as
// written. So the entrypoint reads the plugin itself, as it does for opencode,
// and hands agy a copy with those parts made plain:
//
//	skills       skills/<name>/, the manifest's extra directories included
//	agents       agents/<name>.md with a name, a description and the prompt
//	commands     commands/<name>.md, which agy turns into skills
//	MCP servers  left out of the copy; mcp_config.json, by the same names and
//	             through the same proxy as the role's own
//	hooks        left out, and the log says so

// agyPluginDrop is what the copy does not carry: other CLIs' manifests, which
// would name the parts a second time, and everything that runs by itself.
var agyPluginDrop = []string{
	".claude-plugin", ".codex-plugin", ".gemini-plugin", ".cursor-plugin", "plugin.json", "gemini-extension.json",
	".mcp.json", "mcp_config.json", "hooks", "hooks.json", "sidecars", "agents", "commands",
}

func (antigravity) ImportPlugin(ctx context.Context, r *Run, p pluginSource) error {
	if from, taken := r.agyPlugins[p.plugin]; taken {
		// agy keeps plugins by name alone, so the second would replace the
		// first.
		return fmt.Errorf("a plugin of this name was already installed from %s", from)
	}
	staging := filepath.Join(r.layout.RunPrivate, "agy-plugins", p.plugin)
	defer func() { _ = os.RemoveAll(staging) }()
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	// Where agy will put it, and what ${CLAUDE_PLUGIN_ROOT} has to say.
	dest := filepath.Join(r.agyConfigDir(), "plugins", p.plugin)
	if err := copyPluginTree(p.dir, staging, dest); err != nil {
		return err
	}
	parts, err := pluginParts(staging, p.entry)
	if err != nil {
		return err
	}
	if pluginHasHooks(staging, parts) {
		r.logf("plugins: %s has hooks; antigravity does not run claude-code hooks as they are written, "+
			"so they are left out", p.id())
	}
	servers, err := pluginMCPServers(staging, parts.MCPServers, p.plugin)
	if err != nil {
		return err
	}
	rewrite := func(s string) string { return strings.ReplaceAll(s, "${CLAUDE_PLUGIN_ROOT}", filepath.ToSlash(dest)) }
	for name, server := range servers {
		servers[name] = server.rewritten(rewrite)
	}

	// Everything is read before anything is removed: a manifest may declare a
	// file that lies in a directory the copy drops.
	files := map[string]string{}
	agents, err := agyComponents(files, "agents", componentFiles(staging, "agents", parts.Agents, ".md"),
		func(name string, meta map[string]string) string {
			return "name: " + yamlString(name) + "\ndescription: " +
				yamlString(orDefault(meta["description"], "The "+name+" agent of the "+p.plugin+" plugin.")) + "\n"
		})
	if err != nil {
		return err
	}
	commands, err := agyComponents(files, "commands", componentFiles(staging, "commands", parts.Commands, ".md"),
		func(name string, meta map[string]string) string {
			return "description: " +
				yamlString(orDefault(meta["description"], "The "+name+" command of the "+p.plugin+" plugin.")) + "\n"
		})
	if err != nil {
		return err
	}
	if err := agySkills(staging, p.dir, dest, parts.Skills); err != nil {
		return err
	}

	for _, name := range agyPluginDrop {
		if err := os.RemoveAll(filepath.Join(staging, name)); err != nil {
			return err
		}
	}
	manifest, err := json.Marshal(map[string]string{"name": p.plugin, "version": "0.0.0",
		"description": "Installed by haliphron from " + p.marketplace})
	if err != nil {
		return err
	}
	files[filepath.Join(".claude-plugin", "plugin.json")] = string(manifest)
	for rel, body := range files {
		path := filepath.Join(staging, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			return err
		}
	}

	if out, err := r.runPluginCommand(ctx, Command{
		Path: agyCommand, Args: []string{"plugin", "install", staging}, Dir: r.layout.Home, Env: r.agentEnv,
	}); err != nil {
		return fmt.Errorf("%w: %s", err, firstLines(out, 6))
	}
	if len(servers) > 0 {
		if err := r.addAgyMCPServers(servers, true); err != nil {
			return err
		}
	}
	if r.agyPlugins == nil {
		r.agyPlugins = map[string]string{}
	}
	r.agyPlugins[p.plugin] = p.marketplace
	r.logf("plugins: %s: %d agent(s), %d command(s), %d MCP server(s)", p.id(), agents, commands, len(servers))
	return nil
}

// agyComponents renders a plugin's agents or commands into files, each under a
// flat name, with the frontmatter that header writes in place of claude-code's.
func agyComponents(files map[string]string, dir string, from []componentFile,
	header func(name string, meta map[string]string) string) (int, error) {
	count := 0
	for _, file := range from {
		body, err := os.ReadFile(file.path)
		if err != nil {
			return 0, err
		}
		meta, text := splitFrontmatter(string(body))
		rel := strings.TrimSuffix(filepath.ToSlash(file.rel), ".md")
		name := componentName(strings.ReplaceAll(rel, "/", "-"), "")
		if dir == "agents" {
			name = componentName(meta["name"], file.rel)
		}
		files[filepath.Join(dir, name+".md")] = "---\n" + header(name, meta) + "---\n" + text
		count++
	}
	return count, nil
}

// agySkills puts the skills a manifest declares outside skills/ inside it. A
// declared path is one skill, or a directory of them.
//
// Copied from the plugin's source rather than from the staging copy, because
// the path may be the plugin's own root.
func agySkills(staging, source, root string, declared json.RawMessage) error {
	into := filepath.Join(staging, "skills")
	for _, dir := range componentPaths(source, "skills", declared)[1:] {
		found := []string{dir}
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			found = nil
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if _, err := os.Stat(filepath.Join(dir, entry.Name(), "SKILL.md")); err == nil {
					found = append(found, filepath.Join(dir, entry.Name()))
				}
			}
		}
		for _, skill := range found {
			target := filepath.Join(into, componentName("", filepath.Base(skill)+".md"))
			if _, err := os.Stat(target); err == nil {
				continue
			}
			if err := copyPluginTree(skill, target, root); err != nil {
				return err
			}
		}
	}
	return nil
}

// rewritten applies a rewrite to every string of the server.
func (s claudeMCPServer) rewritten(rewrite func(string) string) claudeMCPServer {
	s.Command, s.URL = rewrite(s.Command), rewrite(s.URL)
	s.Args = slices.Clone(s.Args)
	for i, arg := range s.Args {
		s.Args[i] = rewrite(arg)
	}
	each := func(in map[string]string) map[string]string {
		out := make(map[string]string, len(in))
		for key, value := range in {
			out[key] = rewrite(value)
		}
		return out
	}
	s.Env, s.Headers = each(s.Env), each(s.Headers)
	return s
}
