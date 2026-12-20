package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// EnvPrefix prefixes every environment variable: pg.dsn is GITDB_PG_DSN.
const EnvPrefix = "GITDB_"

// field is one settable leaf of a config struct.
type field struct {
	key      string // dotted, e.g. "pg.dsn" or "apply_timeout"
	v        reflect.Value
	def      string
	help     string
	secret   bool
	required bool
	// secretFile is "one" or "list" for a setting naming files of secret material (M4.X1).
	secretFile string
}

func (f field) envName() string {
	return EnvPrefix + strings.ToUpper(strings.NewReplacer(".", "_").Replace(f.key))
}

func (f field) flagName() string {
	return strings.NewReplacer(".", "-", "_", "-").Replace(f.key)
}

// fields walks a pointer to a config struct and returns its leaves in declaration order.
func fields(cfg any) ([]field, error) {
	rv := reflect.ValueOf(cfg)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("config: want a pointer to a struct, got %T", cfg)
	}
	var out []field
	var walk func(v reflect.Value, prefix string) error
	walk = func(v reflect.Value, prefix string) error {
		t := v.Type()
		for i := range t.NumField() {
			sf := t.Field(i)
			key, ok := sf.Tag.Lookup("key")
			if !ok {
				return fmt.Errorf("config: %s.%s has no key tag", t.Name(), sf.Name)
			}
			full := key
			if prefix != "" && key != "" {
				full = prefix + "." + key
			} else if key == "" {
				full = prefix
			}
			fv := v.Field(i)
			if sf.Type.Kind() == reflect.Struct && !isLeaf(sf.Type) {
				if err := walk(fv, full); err != nil {
					return err
				}
				continue
			}
			f := field{
				key: full, v: fv, help: sf.Tag.Get("help"),
				secret: sf.Tag.Get("secret") == "true", required: sf.Tag.Get("required") == "true",
				secretFile: sf.Tag.Get("secretfile"),
			}
			if name, ok := sf.Tag.Lookup("design"); ok {
				d, ok := Defaults[name]
				if !ok {
					return fmt.Errorf("config: %s names design setting %q, which has no default", full, name)
				}
				f.def = d
				if f.help == "" {
					f.help = "design §13 " + name
				}
			} else {
				f.def = sf.Tag.Get("default")
			}
			out = append(out, f)
		}
		return nil
	}
	return out, walk(rv.Elem(), "")
}

func isLeaf(t reflect.Type) bool {
	return t == reflect.TypeFor[Duration]() || t == reflect.TypeFor[Size]()
}

func (f field) set(s string) error {
	switch p := f.v.Addr().Interface().(type) {
	case *string:
		*p = s
	case *int:
		v, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(s), ",", ""))
		if err != nil {
			return fmt.Errorf("%s: invalid integer %q", f.key, s)
		}
		*p = v
	case *float64:
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return fmt.Errorf("%s: invalid number %q", f.key, s)
		}
		*p = v
	case *bool:
		v, err := strconv.ParseBool(s)
		if err != nil {
			return fmt.Errorf("%s: invalid boolean %q", f.key, s)
		}
		*p = v
	case *Duration:
		v, err := ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: %w", f.key, err)
		}
		*p = v
	case *Size:
		v, err := ParseSize(s)
		if err != nil {
			return fmt.Errorf("%s: %w", f.key, err)
		}
		*p = v
	default:
		return fmt.Errorf("%s: unsupported type %s", f.key, f.v.Type())
	}
	return nil
}

func (f field) String() string {
	if f.secret && !f.v.IsZero() {
		return "<redacted>"
	}
	return fmt.Sprint(f.v.Interface())
}

// Options are the inputs to Load. Each is optional.
type Options struct {
	Args     []string  // command-line arguments, without the program name
	Environ  []string  // KEY=VALUE pairs; os.Environ() in production
	Stdout   io.Writer // where --print-config writes
	ReadFile func(string) ([]byte, error)
}

// ErrPrinted is returned after --print-config has printed the effective config. The caller
// should exit 0.
var ErrPrinted = errors.New("config printed")

// Load fills cfg in order: built-in defaults, the YAML file named by --config (or
// GITDB_CONFIG), GITDB_* environment variables, then flags; then the profile's presets
// (Profiles) for the keys none of those set. It then validates cfg.
func Load(name string, cfg any, opts Options) error {
	fs, err := fields(cfg)
	if err != nil {
		return err
	}
	if opts.ReadFile == nil {
		opts.ReadFile = os.ReadFile
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	byKey := make(map[string]field, len(fs))
	for _, f := range fs {
		byKey[f.key] = f
		if f.def != "" {
			if err := f.set(f.def); err != nil {
				return fmt.Errorf("config: default for %s: %w", f.key, err)
			}
		}
	}

	explicit := map[string]bool{} // keys a layer above the defaults set
	env := map[string]string{}
	for _, kv := range opts.Environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}

	// Flags are parsed first so --config is known, but applied last.
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", env[EnvPrefix+"CONFIG"], "YAML config file")
	printConfig := flags.Bool("print-config", false, "print the effective config (secrets redacted) and exit")
	set := map[string]string{}
	for _, f := range fs {
		flags.Func(f.flagName(), f.help, func(s string) error { set[f.key] = s; return nil })
	}
	if err := flags.Parse(opts.Args); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %q", name, flags.Args())
	}

	if *configFile != "" {
		data, err := opts.ReadFile(*configFile)
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		if err := applyYAML(data, byKey, explicit); err != nil {
			return fmt.Errorf("config: %s: %w", *configFile, err)
		}
	}
	for _, f := range fs {
		if v, ok := env[f.envName()]; ok {
			explicit[f.key] = true
			if err := f.set(v); err != nil {
				return fmt.Errorf("config: %s: %w", f.envName(), err)
			}
		}
	}
	for _, f := range fs {
		if v, ok := set[f.key]; ok {
			explicit[f.key] = true
			if err := f.set(v); err != nil {
				return fmt.Errorf("config: --%s: %w", f.flagName(), err)
			}
		}
	}

	if p, ok := byKey["profile"]; ok && p.String() != "" {
		preset, known := Profiles[p.String()]
		if !known {
			return fmt.Errorf("config: unknown profile %q", p.String())
		}
		for k, v := range preset {
			if f, has := byKey[k]; has && !explicit[k] {
				if err := f.set(v); err != nil {
					return fmt.Errorf("config: profile %s: %s: %w", p.String(), k, err)
				}
			}
		}
	}

	if *printConfig {
		if err := Print(opts.Stdout, cfg); err != nil {
			return err
		}
		return ErrPrinted
	}
	return Validate(cfg)
}

// applyYAML sets fields from a YAML document whose nesting mirrors the dotted keys. Unknown
// keys are errors, so a typo never silently leaves a default in place.
func applyYAML(data []byte, byKey map[string]field, explicit map[string]bool) error {
	var doc map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	var walk func(m map[string]any, prefix string) error
	walk = func(m map[string]any, prefix string) error {
		for k, v := range m {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok {
				if err := walk(sub, key); err != nil {
					return err
				}
				continue
			}
			f, ok := byKey[key]
			if !ok {
				return fmt.Errorf("unknown setting %q", key)
			}
			explicit[key] = true
			if err := f.set(fmt.Sprint(v)); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(doc, "")
}

// Print writes the effective config as sorted key = value lines, with secrets redacted.
func Print(w io.Writer, cfg any) error {
	fs, err := fields(cfg)
	if err != nil {
		return err
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].key < fs[j].key })
	for _, f := range fs {
		if _, err := fmt.Fprintf(w, "%s = %s\n", f.key, f); err != nil {
			return err
		}
	}
	return nil
}
