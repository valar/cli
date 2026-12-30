package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/valar/cli/api"
	"github.com/valar/cli/config"
)

// The zero value gives the expected type without encoding platform defaults.
var settingTypes = map[string]any{
	api.SettingCPU: 0, api.SettingMemory: 0, api.SettingHTTP: false, api.SettingMinRunning: 0,
	api.SettingPort: 0, api.SettingProtocol: "", api.SettingRequestTimeout: 0,
}

const raiseHint = "Raising cpu, memory, minRunning or requestTimeout needs a token with full access (scope all), and the project's budget caps what its services request; 'valar service settings' shows the budget."

// settingsRefusal adds a hint to a settings change the server refused for
// scope or budget. Its exit code stays that of the response.
func settingsRefusal(err error) error {
	var apiErr api.Error
	var jsonErr api.JSONError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden &&
		errors.As(apiErr.ServerError, &jsonErr) && jsonErr.Field != "" {
		return fmt.Errorf("%w\n%s", err, raiseHint)
	}
	return err
}

// applyDeclaredSettings sends the settings .valar.yml declares, so that the
// deployment a push creates pins them. It sends nothing if none are declared.
func applyDeclaredSettings(client *api.Client, cfg *config.ValidatedServiceConfig) error {
	declared := cfg.Unwrap().Deployment.Settings()
	if declared == nil {
		return nil
	}
	if _, err := client.PatchSettings(cfg.Project(), cfg.Service(), declared); err != nil {
		return settingsRefusal(fmt.Errorf("applying the settings in %s: %w", functionConfiguration, err))
	}
	return nil
}

var settingsService string

var serviceSettingsCmd = &cobra.Command{
	Use:   "settings [service]",
	Short: "Show the service's settings, which of them were set, and their limits.",
	Long: `Show the service's settings, which of them were set, and their limits.

cpu is in millicores, memory in MiB and requestTimeout in seconds (1-300).
port overrides the image's port. protocol is http1 or h2c on platforms that
support it. Unset settings use the platform defaults. A change takes effect
with the next deployment, which pins the settings it runs with. Raising cpu,
memory, minRunning or requestTimeout needs a token with full access, within
the project's budget.`,
	Args: cobra.MaximumNArgs(1),
	Run: runAndHandle(func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 {
			settingsService = args[0]
		}
		client, cfg, err := settingsTarget()
		if err != nil {
			return err
		}
		view, err := client.ServiceSettings(cfg.Project(), cfg.Service())
		if err != nil {
			return err
		}
		return printSettings(stdout, view)
	}),
}

var serviceSettingsSetCmd = &cobra.Command{
	Use:   "set name=value...",
	Short: "Change settings, such as port=8080 protocol=http1 requestTimeout=60.",
	Args:  cobra.MinimumNArgs(1),
	Run: runAndHandle(func(cmd *cobra.Command, args []string) error {
		return patchSettings(args, false)
	}),
}

var serviceSettingsResetCmd = &cobra.Command{
	Use:   "reset name...",
	Short: "Reset settings to the platform's defaults.",
	Args:  cobra.MinimumNArgs(1),
	Run: runAndHandle(func(cmd *cobra.Command, args []string) error {
		return patchSettings(args, true)
	}),
}

func settingsTarget() (*api.Client, *config.ValidatedServiceConfig, error) {
	cfg, err := config.NewServiceConfigWithFallback(functionConfiguration, &settingsService, globalConfiguration)
	if err != nil {
		return nil, nil, err
	}
	client, err := globalConfiguration.APIClient()
	if err != nil {
		return nil, nil, err
	}
	return client, cfg, nil
}

func patchSettings(args []string, reset bool) error {
	// Validate known arguments before opening a connection. If discovery
	// needs a client, reuse it for the patch.
	var client *api.Client
	var cfg *config.ValidatedServiceConfig
	patch, err := parseSettings(args, reset, func() (*api.SettingsView, error) {
		var err error
		client, cfg, err = settingsTarget()
		if err != nil {
			return nil, err
		}
		return client.ServiceSettings(cfg.Project(), cfg.Service())
	})
	if err != nil {
		return err
	}
	if client == nil {
		client, cfg, err = settingsTarget()
		if err != nil {
			return err
		}
	}
	view, err := client.PatchSettings(cfg.Project(), cfg.Service(), patch)
	if err != nil {
		return settingsRefusal(err)
	}
	return printSettings(stdout, view)
}

func unknownSetting(name string) error {
	return newError(kindInvalid, "unknown setting %q, known settings are %s", name, strings.Join(slices.Sorted(maps.Keys(settingTypes)), ", "))
}

// parseSettings discovers new setting names and types only when needed.
// Known settings still need just one PATCH. For new settings, use the
// server's type rather than guessing whether e.g. "123" is a string.
func parseSettings(args []string, reset bool, lookup func() (*api.SettingsView, error)) (api.SettingsPatch, error) {
	patch := api.SettingsPatch{}
	var view *api.SettingsView
	for _, arg := range args {
		name, value, ok := strings.Cut(arg, "=")
		if !reset && !ok {
			return nil, newError(kindInvalid, "%q is not name=value", arg)
		}
		if reset && ok {
			return nil, newError(kindInvalid, "reset expects a setting name, got %q", arg)
		}
		if name == "" {
			return nil, unknownSetting(name)
		}
		if _, dup := patch[name]; dup {
			return nil, newError(kindInvalid, "%s is given twice", name)
		}
		sample, known := settingTypes[name]
		if !known {
			if view == nil {
				var err error
				view, err = lookup()
				if err != nil {
					return nil, err
				}
			}
			raw, found := view.Settings.Extra[name]
			if !found {
				return nil, unknownSetting(name)
			}
			if err := json.Unmarshal(raw, &sample); err != nil {
				return nil, err
			}
		}
		if reset {
			patch[name] = nil
			continue
		}
		switch sample.(type) {
		case string:
			patch[name] = value
		case bool:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return nil, newError(kindInvalid, "%s must be true or false", name)
			}
			patch[name] = b
		case int, float64:
			n, err := strconv.Atoi(value)
			if err != nil {
				return nil, newError(kindInvalid, "%s must be an integer", name)
			}
			patch[name] = n
		default:
			return nil, newError(kindInvalid, "cannot infer the type of setting %q", name)
		}
	}
	return patch, nil
}

// printSettings prints the settings as a table, or the server's response with
// --json.
func printSettings(w io.Writer, view *api.SettingsView) error {
	return emit(w, view.Raw, func(w io.Writer) error {
		s, l := view.Settings, view.Limits
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SETTING\tVALUE\tSOURCE\tBOUNDS")
		row := func(name, value, bound string) {
			source := "default"
			if slices.Contains(view.Explicit, name) {
				source = "set"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, value, source, bound)
		}
		row(api.SettingCPU, strconv.Itoa(s.CPU), boundText(l.CPU, "millicores"))
		row(api.SettingMemory, strconv.Itoa(s.Memory), boundText(l.Memory, "MiB"))
		row(api.SettingHTTP, strconv.FormatBool(s.HTTP), "")
		row(api.SettingMinRunning, strconv.Itoa(s.MinRunning), boundText(l.MinRunning, ""))
		if s.Port != nil {
			row(api.SettingPort, strconv.Itoa(*s.Port), boundText(l.Port, ""))
		} else if _, present := s.Extra[api.SettingPort]; present {
			row(api.SettingPort, "auto", boundText(l.Port, ""))
		}
		if s.Protocol != "" {
			row(api.SettingProtocol, s.Protocol, "")
		}
		if s.RequestTimeout != 0 {
			row(api.SettingRequestTimeout, strconv.Itoa(s.RequestTimeout), boundText(l.RequestTimeout, "seconds"))
		}
		for _, name := range slices.Sorted(maps.Keys(s.Extra)) {
			if name == api.SettingPort {
				continue
			}
			value := string(s.Extra[name])
			if unquoted, err := strconv.Unquote(value); err == nil && !strings.ContainsAny(unquoted, "\t\r\n") {
				value = unquoted
			}
			row(name, value, "")
		}
		tw.Flush()
		if b := l.Budget; b != nil {
			fmt.Fprintf(w, "Project budget: %d of %d MiB memory, %d of %d millicores CPU.\n",
				b.Memory.Used, b.Memory.Allowed, b.CPU.Used, b.CPU.Allowed)
		}
		if r := l.RunningInstances; r != nil {
			fmt.Fprintf(w, "Instances that always run: %d of %d.\n", r.Used, r.Allowed)
		}
		return nil
	})
}

func boundText(b api.SettingsBound, unit string) string {
	if b.Max == 0 {
		return ""
	}
	text := fmt.Sprintf("%d-%d", b.Min, b.Max)
	if unit != "" {
		text += " " + unit
	}
	if b.Step > 1 {
		text += fmt.Sprintf(", steps of %d", b.Step)
	}
	return text
}

func initSettingsCmd() {
	serviceSettingsCmd.PersistentFlags().StringVarP(&settingsService, "service", "s", "", "The service to target")
	serviceSettingsCmd.AddCommand(serviceSettingsSetCmd, serviceSettingsResetCmd)
	serviceCmd.AddCommand(serviceSettingsCmd)
}
