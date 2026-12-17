package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

const defaultCommandTimeout = 25 * time.Second

// App encapsulates CLI dependencies for testable execution.
type App struct {
	Version string
	Client  *cnmc.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	RunMCP  func(ctx context.Context, client *cnmc.Client, in io.Reader, out io.Writer) error
}

// Run executes the CLI command and returns a stable exit code (0/1/2/3).
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Client == nil {
		a.Client = cnmc.NewClient()
	}
	if a.Version == "" {
		a.Version = "dev"
	}

	if len(args) == 0 {
		if err := writeUsage(a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "--help":
		if len(rest) > 0 {
			return writeError(a.Stderr, EffectiveHumanFlag(rest), &cnmc.ValidationError{Message: fmt.Sprintf("unexpected argument %q for %s", rest[0], cmd)})
		}
		if err := writeUsage(a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	case "help":
		return a.runHelp(rest)
	case "version", "--version":
		return a.runVersion(rest)
	case "electricity":
		return a.runElectricity(ctx, rest)
	case "gas":
		return a.runGas(ctx, rest)
	case "offers":
		return a.runOffers(ctx, rest)
	case "params":
		return a.runParams(ctx, rest)
	case "pvpc-date":
		return a.runPVPCDate(ctx, rest)
	case "provinces":
		return a.runProvinces(ctx, rest)
	case "mcp":
		return a.runMCP(ctx, rest)
	default:
		return writeError(a.Stderr, EffectiveHumanFlag(args), &cnmc.ValidationError{Message: fmt.Sprintf("unknown command %q (run 'comparador-energia help' for usage)", cmd)})
	}
}

func (a *App) runHelp(args []string) int {
	if len(args) == 0 {
		if err := writeUsage(a.Stdout); err != nil {
			return writeError(a.Stderr, false, err)
		}
		return ExitOK
	}
	if len(args) > 1 {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &cnmc.ValidationError{Message: "help accepts at most one command name"})
	}
	if strings.HasPrefix(args[0], "-") {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &cnmc.ValidationError{Message: fmt.Sprintf("unknown flag %q for help", args[0])})
	}
	text, ok := commandHelpText(args[0])
	if !ok {
		return writeError(a.Stderr, false, &cnmc.ValidationError{Message: fmt.Sprintf("unknown help topic %q", args[0])})
	}
	if _, err := io.WriteString(a.Stdout, text); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runVersion(args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("version")
	var human bool
	fs.BoolVar(&human, "human", false, "human-readable output")
	pos, err := parseFlags(fs, args, map[string]bool{"--human": true, "-human": true}, nil)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("unexpected argument %q", pos[0])})
	}
	if human {
		if _, err := fmt.Fprintf(a.Stdout, "comparador-energia-cli %s\n", sanitizeText(a.Version)); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, map[string]string{"name": "comparador-energia-cli", "version": a.Version}); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 {
		return writeError(a.Stderr, EffectiveHumanFlag(args), &cnmc.ValidationError{Message: fmt.Sprintf("mcp does not accept arguments (got %q)", args[0])})
	}
	if a.RunMCP == nil {
		return writeError(a.Stderr, false, fmt.Errorf("MCP server runner is not configured"))
	}
	if err := a.RunMCP(ctx, a.Client, a.Stdin, a.Stdout); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runElectricity(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("electricity")
	var (
		postalCode        string
		tariff            string
		powerStr          string
		powerP1Str        string
		powerP2Str        string
		consumptionStr    string
		consumptionP1Str  string
		consumptionP2Str  string
		consumptionP3Str  string
		home              bool
		includeServices   bool
		includePermanence bool
		greenOnly         bool
		limitStr          string
		offsetStr         string
		human             bool
		timeout           time.Duration
	)
	fs.StringVar(&postalCode, "postal-code", "", "5-digit Spanish postal code (01001-52999)")
	fs.StringVar(&tariff, "tariff", "2.0TD", "electricity tariff (2.0TD)")
	fs.StringVar(&powerStr, "power", "", "contracted power in kW for P1 and P2 (default 3.5)")
	fs.StringVar(&powerP1Str, "power-p1", "", "optional peak contracted power in kW (0.1..15.0)")
	fs.StringVar(&powerP2Str, "power-p2", "", "optional valley contracted power in kW (0.1..15.0)")
	fs.StringVar(&consumptionStr, "consumption", "", "annual consumption in kWh (default 2600)")
	fs.StringVar(&consumptionP1Str, "consumption-p1", "", "optional peak period (P1) consumption in kWh")
	fs.StringVar(&consumptionP2Str, "consumption-p2", "", "optional flat period (P2) consumption in kWh")
	fs.StringVar(&consumptionP3Str, "consumption-p3", "", "optional valley period (P3) consumption in kWh")
	fs.BoolVar(&home, "home", true, "residential dwelling (vivienda=true)")
	fs.BoolVar(&includeServices, "include-services", false, "include offers requiring additional services")
	fs.BoolVar(&includePermanence, "include-permanence", false, "include offers with permanence commitment/penalty")
	fs.BoolVar(&greenOnly, "green-only", false, "filter to certified 100% renewable offers")
	fs.StringVar(&limitStr, "limit", strconv.Itoa(cnmc.DefaultComparatorLimit), "maximum offers to return (0 = all after offset)")
	fs.StringVar(&offsetStr, "offset", "0", "number of ranked offers to skip")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--home": true, "-home": true,
		"--include-services": true, "-include-services": true,
		"--include-permanence": true, "-include-permanence": true,
		"--green-only": true, "-green-only": true,
		"--human": true, "-human": true,
	}
	valFlags := map[string]bool{
		"--postal-code": true, "-postal-code": true,
		"--tariff": true, "-tariff": true,
		"--power": true, "-power": true,
		"--power-p1": true, "-power-p1": true,
		"--power-p2": true, "-power-p2": true,
		"--consumption": true, "-consumption": true,
		"--consumption-p1": true, "-consumption-p1": true,
		"--consumption-p2": true, "-consumption-p2": true,
		"--consumption-p3": true, "-consumption-p3": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("electricity does not accept positional arguments (got %q)", pos[0])})
	}
	if postalCode == "" {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--postal-code is required"})
	}

	limit, err := parseStrictBase10Int(limitStr, "limit")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	offset, err := parseStrictBase10Int(offsetStr, "offset")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}

	opts := cnmc.ElectricityOptions{
		PostalCode:        postalCode,
		Tariff:            tariff,
		Home:              home,
		IncludeServices:   includeServices,
		IncludePermanence: includePermanence,
		GreenOnly:         greenOnly,
		Limit:             limit,
		Offset:            offset,
	}

	if powerStr != "" {
		v, err := cnmc.ParseStrictPowerKW(powerStr, "--power")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.PowerKW = v
		opts.PowerSet = true
	}
	if powerP1Str != "" {
		v, err := cnmc.ParseStrictPowerKW(powerP1Str, "--power-p1")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.PowerP1KW = &v
	}
	if powerP2Str != "" {
		v, err := cnmc.ParseStrictPowerKW(powerP2Str, "--power-p2")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.PowerP2KW = &v
	}
	if consumptionStr != "" {
		v, err := parseStrictBase10Int(consumptionStr, "consumption")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.ConsumptionKWh = v
		opts.ConsumptionSet = true
	}
	if consumptionP1Str != "" {
		v, err := parseStrictBase10Int(consumptionP1Str, "consumption-p1")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.ConsumptionP1KWh = &v
	}
	if consumptionP2Str != "" {
		v, err := parseStrictBase10Int(consumptionP2Str, "consumption-p2")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.ConsumptionP2KWh = &v
	}
	if consumptionP3Str != "" {
		v, err := parseStrictBase10Int(consumptionP3Str, "consumption-p3")
		if err != nil {
			return writeError(a.Stderr, human, err)
		}
		opts.ConsumptionP3KWh = &v
	}

	if _, err := cnmc.ResolveElectricityOptions(opts); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.CompareElectricity(reqCtx, opts)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderElectricityHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runGas(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("gas")
	var (
		postalCode        string
		tariff            string
		consumptionStr    string
		home              bool
		includeServices   bool
		includePermanence bool
		limitStr          string
		offsetStr         string
		human             bool
		timeout           time.Duration
	)
	fs.StringVar(&postalCode, "postal-code", "", "5-digit Spanish postal code (01001-52999)")
	fs.StringVar(&tariff, "tariff", "", "gas tariff: RL.1, RL.2, or RL.3 (auto-selected from consumption if omitted)")
	fs.StringVar(&consumptionStr, "consumption", strconv.Itoa(cnmc.DefaultGasConsumption), "annual gas consumption in kWh")
	fs.BoolVar(&home, "home", true, "residential dwelling (vivienda=true)")
	fs.BoolVar(&includeServices, "include-services", false, "include offers requiring additional services")
	fs.BoolVar(&includePermanence, "include-permanence", false, "include offers with permanence commitment/penalty")
	fs.StringVar(&limitStr, "limit", strconv.Itoa(cnmc.DefaultComparatorLimit), "maximum offers to return (0 = all after offset)")
	fs.StringVar(&offsetStr, "offset", "0", "number of ranked offers to skip")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--home": true, "-home": true,
		"--include-services": true, "-include-services": true,
		"--include-permanence": true, "-include-permanence": true,
		"--human": true, "-human": true,
	}
	valFlags := map[string]bool{
		"--postal-code": true, "-postal-code": true,
		"--tariff": true, "-tariff": true,
		"--consumption": true, "-consumption": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("gas does not accept positional arguments (got %q)", pos[0])})
	}
	if postalCode == "" {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--postal-code is required"})
	}

	consumption, err := parseStrictBase10Int(consumptionStr, "consumption")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	limit, err := parseStrictBase10Int(limitStr, "limit")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	offset, err := parseStrictBase10Int(offsetStr, "offset")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}

	opts := cnmc.GasOptions{
		PostalCode:        postalCode,
		Tariff:            tariff,
		ConsumptionKWh:    consumption,
		Home:              home,
		IncludeServices:   includeServices,
		IncludePermanence: includePermanence,
		Limit:             limit,
		Offset:            offset,
	}
	if _, err := cnmc.ResolveGasOptions(opts); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.CompareGas(reqCtx, opts)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderGasHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runOffers(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("offers")
	var (
		dateStr      string
		offerType    string
		query        string
		greenOnly    bool
		noPermanence bool
		limitStr     string
		offsetStr    string
		human        bool
		timeout      time.Duration
	)
	fs.StringVar(&dateStr, "date", "", "catalog date (YYYY-MM-DD or dd/MM/yyyy; default today in Europe/Madrid)")
	fs.StringVar(&offerType, "type", "", "supply type filter: electricity, gas, or combined")
	fs.StringVar(&query, "query", "", "accent-insensitive text filter across offer name, company, brand, description")
	fs.BoolVar(&greenOnly, "green-only", false, "filter to electricity offers marked as renewable")
	fs.BoolVar(&noPermanence, "no-permanence", false, "filter to offers explicitly without permanence")
	fs.StringVar(&limitStr, "limit", strconv.Itoa(cnmc.DefaultCatalogLimit), "maximum offers to return (0 = all after offset)")
	fs.StringVar(&offsetStr, "offset", "0", "number of matching offers to skip")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{
		"--green-only": true, "-green-only": true,
		"--no-permanence": true, "-no-permanence": true,
		"--human": true, "-human": true,
	}
	valFlags := map[string]bool{
		"--date": true, "-date": true,
		"--type": true, "-type": true,
		"--query": true, "-query": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("offers does not accept positional arguments (got %q)", pos[0])})
	}

	limit, err := parseStrictBase10Int(limitStr, "limit")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	offset, err := parseStrictBase10Int(offsetStr, "offset")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}

	opts := cnmc.OffersOptions{
		Date:         dateStr,
		Type:         offerType,
		Query:        query,
		GreenOnly:    greenOnly,
		NoPermanence: noPermanence,
		Limit:        limit,
		Offset:       offset,
	}
	if _, _, _, err := cnmc.ValidateOffersOptions(opts, a.Client.Now()); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.ListOffers(reqCtx, opts)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderOffersHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runParams(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("params")
	var (
		dateStr   string
		group     string
		query     string
		limitStr  string
		offsetStr string
		human     bool
		timeout   time.Duration
	)
	fs.StringVar(&dateStr, "date", "", "effective date (YYYY-MM-DD or dd/MM/yyyy; default today in Europe/Madrid)")
	fs.StringVar(&group, "group", "", "accent-insensitive filter by parameter group")
	fs.StringVar(&query, "query", "", "accent-insensitive text filter across parameter name, group, value")
	fs.StringVar(&limitStr, "limit", strconv.Itoa(cnmc.DefaultParamsLimit), "maximum parameters to return (0 = all after offset)")
	fs.StringVar(&offsetStr, "offset", "0", "number of matching parameters to skip")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--date": true, "-date": true,
		"--group": true, "-group": true,
		"--query": true, "-query": true,
		"--limit": true, "-limit": true,
		"--offset": true, "-offset": true,
		"--timeout": true, "-timeout": true,
	}

	pos, err := parseFlags(fs, args, boolFlags, valFlags)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("params does not accept positional arguments (got %q)", pos[0])})
	}

	limit, err := parseStrictBase10Int(limitStr, "limit")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	offset, err := parseStrictBase10Int(offsetStr, "offset")
	if err != nil {
		return writeError(a.Stderr, human, err)
	}

	opts := cnmc.ParamsOptions{
		Date:   dateStr,
		Group:  group,
		Query:  query,
		Limit:  limit,
		Offset: offset,
	}
	if _, _, err := cnmc.ValidateParamsOptions(opts, a.Client.Now()); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.ListParams(reqCtx, opts)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderParamsHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runPVPCDate(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("pvpc-date")
	var (
		human   bool
		timeout time.Duration
	)
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	pos, err := parseFlags(fs, args, map[string]bool{"--human": true, "-human": true}, map[string]bool{"--timeout": true, "-timeout": true})
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("pvpc-date does not accept positional arguments (got %q)", pos[0])})
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.LatestPVPCDate(reqCtx)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderPVPCDateHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runProvinces(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("provinces")
	var (
		query   string
		human   bool
		timeout time.Duration
	)
	fs.StringVar(&query, "query", "", "accent-insensitive filter by province name or postal prefix")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	pos, err := parseFlags(fs, args,
		map[string]bool{"--human": true, "-human": true},
		map[string]bool{"--query": true, "-query": true, "--timeout": true, "-timeout": true},
	)
	if err != nil {
		return writeError(a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, human, &cnmc.ValidationError{Message: fmt.Sprintf("provinces does not accept positional arguments (got %q)", pos[0])})
	}
	if err := cnmc.ValidateProvincesQuery(query); err != nil {
		return writeError(a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.ListProvinces(reqCtx, query)
	if err != nil {
		return writeError(a.Stderr, human, err)
	}
	if err := reqCtx.Err(); err != nil {
		return writeError(a.Stderr, human, err)
	}
	if human {
		if err := renderProvincesHuman(a.Stdout, res); err != nil {
			return writeError(a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(a.Stdout, res); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parseStrictBase10Int(raw, flagName string) (int, error) {
	if cnmc.HasInvalidInputText(raw) {
		return 0, &cnmc.ValidationError{Message: fmt.Sprintf("invalid --%s: contains invalid UTF-8 or control characters", flagName)}
	}
	if raw == "" {
		return 0, &cnmc.ValidationError{Message: fmt.Sprintf("--%s must not be empty", flagName)}
	}
	start := 0
	if raw[0] == '-' {
		start = 1
		if len(raw) == 1 {
			return 0, &cnmc.ValidationError{Message: fmt.Sprintf("invalid --%s %q: expected base-10 integer", flagName, raw)}
		}
	}
	digits := raw[start:]
	if len(digits) > 1 && digits[0] == '0' {
		return 0, &cnmc.ValidationError{Message: fmt.Sprintf("invalid --%s %q: leading zeros are not allowed (base-10 integer expected)", flagName, raw)}
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, &cnmc.ValidationError{Message: fmt.Sprintf("invalid --%s %q: expected base-10 integer", flagName, raw)}
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, &cnmc.ValidationError{Message: fmt.Sprintf("invalid --%s %q: integer out of range", flagName, raw)}
	}
	return v, nil
}

// EffectiveHumanFlag mirrors Go's flag bool parsing (strconv.ParseBool, respecting "--").
func EffectiveHumanFlag(args []string) bool {
	human := false
	for _, tok := range args {
		if tok == "--" {
			break
		}
		if tok == "--human" || tok == "-human" {
			human = true
			continue
		}
		if strings.HasPrefix(tok, "--human=") || strings.HasPrefix(tok, "-human=") {
			idx := strings.IndexByte(tok, '=')
			if v, err := strconv.ParseBool(tok[idx+1:]); err == nil {
				human = v
			}
		}
	}
	return human
}

func canonicalFlagName(tok string) string {
	return "--" + strings.TrimLeft(tok, "-")
}

func parseFlags(fs *flag.FlagSet, args []string, boolFlags, valFlags map[string]bool) ([]string, error) {
	var flagArgs []string
	var posArgs []string
	seenFlags := map[string]bool{}

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			posArgs = append(posArgs, tok)
			continue
		}
		if tok == "-h" || tok == "--help" {
			return nil, &cnmc.ValidationError{Message: fmt.Sprintf("run 'comparador-energia help %s' for command usage", fs.Name())}
		}
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			name := tok[:eq]
			val := tok[eq+1:]
			canon := canonicalFlagName(name)
			if valFlags[name] {
				if seenFlags[canon] {
					return nil, &cnmc.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
				}
				seenFlags[canon] = true
				if !utf8.ValidString(val) {
					return nil, &cnmc.ValidationError{Message: fmt.Sprintf("%s contains invalid UTF-8", canon)}
				}
				if strings.TrimSpace(val) == "" {
					return nil, &cnmc.ValidationError{Message: fmt.Sprintf("%s must not be empty", canon)}
				}
				flagArgs = append(flagArgs, tok)
				continue
			}
			if boolFlags[name] {
				if seenFlags[canon] {
					return nil, &cnmc.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
				}
				seenFlags[canon] = true
				if _, err := strconv.ParseBool(val); err != nil {
					return nil, &cnmc.ValidationError{Message: fmt.Sprintf("invalid boolean value %q for %s", val, canon)}
				}
				flagArgs = append(flagArgs, tok)
				continue
			}
			return nil, &cnmc.ValidationError{Message: fmt.Sprintf("unknown flag %q", name)}
		}
		if boolFlags[tok] {
			canon := canonicalFlagName(tok)
			if seenFlags[canon] {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
			}
			seenFlags[canon] = true
			flagArgs = append(flagArgs, tok)
			continue
		}
		if valFlags[tok] {
			canon := canonicalFlagName(tok)
			if seenFlags[canon] {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("duplicate flag %s", canon)}
			}
			seenFlags[canon] = true
			if i+1 >= len(args) {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("flag %s requires a value", tok)}
			}
			next := args[i+1]
			if next == "--" || (strings.HasPrefix(next, "-") && next != "-") {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("flag %s requires a value (got option %q; pass %s=%s for a literal leading dash)", tok, next, tok, next)}
			}
			if !utf8.ValidString(next) {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("%s contains invalid UTF-8", canon)}
			}
			if strings.TrimSpace(next) == "" {
				return nil, &cnmc.ValidationError{Message: fmt.Sprintf("%s must not be empty", canon)}
			}
			flagArgs = append(flagArgs, tok, next)
			i++
			continue
		}
		return nil, &cnmc.ValidationError{Message: fmt.Sprintf("unknown flag %q", tok)}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, &cnmc.ValidationError{Message: err.Error()}
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func writeUsage(w io.Writer) error {
	const usage = `comparador-energia — Spain CNMC Energy Offers Comparator CLI & read-only stdio MCP server

Usage:
  comparador-energia <command> [flags]

Commands:
  electricity        Compare electricity tariffs (2.0TD + PVPC) for a Spanish postal code
  gas                Compare natural gas tariffs (RL.1/RL.2/RL.3 + TUR) for a Spanish postal code
  offers             List active energy offers from CNMC OpenAPI (/api/APIPublica/ofertas)
  params             List CNMC regulatory parameters (/api/APIPublica/parametros)
  pvpc-date          Show the latest available PVPC pricing date
  provinces          List Spanish provinces and postal code prefixes
  mcp                Run read-only JSON-RPC 2.0 MCP server over stdio
  version            Print CLI version
  help [command]     Show general or per-command help (plain text)

Common flags:
  --human            Terminal-safe human output (default: JSON for data commands and version; help is text, mcp is JSON-RPC stdio)
  --timeout <dur>    Network and response-processing deadline (default: 25s)

Exit codes:
  0  Success
  1  Upstream, network, rate-limit (403/429), malformed response, or stdout write error
  2  Invalid arguments, flags, numeric/date/postal bounds, or invalid COMPARADOR_ENERGIA_BASE_URL
  3  Resource not found
`
	_, err := io.WriteString(w, usage)
	return err
}

func commandHelpText(cmd string) (string, bool) {
	switch cmd {
	case "electricity":
		return "Usage: comparador-energia electricity --postal-code <01001-52999> [--tariff 2.0TD]\n" +
			"       [--power 3.5] [--power-p1 <kW>] [--power-p2 <kW>]\n" +
			"       [--consumption 2600 | --consumption-p1 <kWh> --consumption-p2 <kWh> --consumption-p3 <kWh>]\n" +
			"       [--home=true|false] [--include-services] [--include-permanence] [--green-only]\n" +
			"       [--limit 20] [--offset 0] [--human] [--timeout 25s]\n" +
			"Compare electricity offers via CNMC's public web comparator (/api/publico/ofertas/electricidad).\n" +
			"When only --consumption is provided, P1/P2/P3 splits use CNMC's observed 2.0TD default ratios (P2=floor(24.6%), P3=floor(46.8%), P1=remainder).\n", true
	case "gas":
		return "Usage: comparador-energia gas --postal-code <01001-52999> [--consumption 6000] [--tariff RL.1|RL.2|RL.3]\n" +
			"       [--home=true|false] [--include-services] [--include-permanence]\n" +
			"       [--limit 20] [--offset 0] [--human] [--timeout 25s]\n" +
			"Compare natural gas offers (including regulated TUR) via CNMC's public web comparator (/api/publico/ofertas/gas).\n" +
			"Supported scope is RL.1 (1-5000 kWh), RL.2 (5001-15000 kWh), and RL.3 (15001-50000 kWh); explicit --tariff must match consumption.\n", true
	case "offers":
		return "Usage: comparador-energia offers [--date YYYY-MM-DD|dd/MM/yyyy] [--type electricity|gas|combined]\n" +
			"       [--query <text>] [--green-only] [--no-permanence] [--limit 20] [--offset 0] [--human] [--timeout 25s]\n" +
			"List active energy offers from CNMC's official OpenAPI endpoint (/api/APIPublica/ofertas).\n" +
			"Note: upstream often returns nombreEmpresa: null; missing company/brand fields are omitted rather than fabricated.\n", true
	case "params":
		return "Usage: comparador-energia params [--date YYYY-MM-DD|dd/MM/yyyy] [--group <text>] [--query <text>]\n" +
			"       [--limit 50] [--offset 0] [--human] [--timeout 25s]\n" +
			"List regulatory parameters from CNMC's official OpenAPI endpoint (/api/APIPublica/parametros).\n" +
			"Preserves raw values and parses Spanish comma decimals into value_numeric when valid.\n", true
	case "pvpc-date":
		return "Usage: comparador-energia pvpc-date [--human] [--timeout 25s]\n" +
			"Fetch the latest available PVPC pricing date from CNMC (/api/publico/preciosPVPC/ultimaFecha).\n", true
	case "provinces":
		return "Usage: comparador-energia provinces [--query <text>] [--human] [--timeout 25s]\n" +
			"List Spanish provinces and postal code prefixes from CNMC (/api/publico/provincias).\n", true
	case "mcp":
		return "Usage: comparador-energia mcp\nRun the strictly read-only JSON-RPC 2.0 MCP server over stdin/stdout.\n", true
	case "version":
		return "Usage: comparador-energia version [--human]\nPrint the CLI version (JSON by default, plain text with --human).\n", true
	case "help":
		return "Usage: comparador-energia help [command]\nShow general usage or detailed help for one command (electricity, gas, offers, params, pvpc-date, provinces, mcp, version, help).\n", true
	default:
		return "", false
	}
}
