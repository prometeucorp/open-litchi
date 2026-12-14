package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
)

const (
	defaultWaitTimeout = 15 * time.Minute
	maxTokenStdinBytes = 16 * 1024
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func registerGlobalFlags(fs *flag.FlagSet, overrides *ConfigOverrides) {
	fs.StringVar(&overrides.ServerURL, "server", overrides.ServerURL, "Control Plane server URL (overrides LITCHI_SERVER_URL and config)")
	fs.StringVar(&overrides.AuthToken, "token", overrides.AuthToken, "Bearer auth token (overrides LITCHI_AUTH_TOKEN and config)")
	fs.StringVar(&overrides.ConfigPath, "config", overrides.ConfigPath, "Path to litchi config.json (overrides LITCHI_CONFIG)")
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func requireConfiguredClient(rt Runtime, overrides ConfigOverrides) (*Client, Config, error) {
	cfg, _, err := LoadConfig(rt, overrides)
	if err != nil {
		return nil, Config{}, err
	}
	if cfg.ServerURL == "" {
		return nil, Config{}, errors.New("not logged in: run `litchi login --server <url>` or set LITCHI_SERVER_URL")
	}
	client, err := NewClient(cfg.ServerURL, cfg.AuthToken, rt.HTTPClient)
	if err != nil {
		return nil, Config{}, err
	}
	return client, cfg, nil
}

func runLogin(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi login", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	tokenStdin := fs.Bool("token-stdin", false, "Read auth token from stdin")
	jsonOut := fs.Bool("json", false, "Output login result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errUsage{msg: fmt.Sprintf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))}
	}

	explicitToken := strings.TrimSpace(overrides.AuthToken)
	if *tokenStdin && explicitToken != "" {
		return errUsage{msg: "--token and --token-stdin are mutually exclusive"}
	}

	token := explicitToken
	if *tokenStdin {
		raw, err := io.ReadAll(io.LimitReader(rt.Stdin, maxTokenStdinBytes))
		if err != nil {
			return fmt.Errorf("read token from stdin: %w", err)
		}
		token = strings.TrimSpace(string(raw))
		if token == "" {
			return errUsage{msg: "no token received on stdin"}
		}
	}

	existingCfg, cfgPath, err := LoadConfig(rt, ConfigOverrides{ConfigPath: overrides.ConfigPath})
	if err != nil {
		return err
	}

	serverURL := firstNonEmpty(overrides.ServerURL, rt.Getenv(EnvServerURL), existingCfg.ServerURL)
	if serverURL == "" {
		return errUsage{msg: "--server is required"}
	}
	if token == "" && !*tokenStdin {
		token = strings.TrimSpace(rt.Getenv(EnvAuthToken))
	}

	normServer, err := NormalizeServerURL(serverURL)
	if err != nil {
		return err
	}

	client, err := NewClient(normServer, token, rt.HTTPClient)
	if err != nil {
		return err
	}

	info, err := client.GetServerInfo(ctx)
	if err != nil {
		return fmt.Errorf("verify server %s: %w", normServer, err)
	}

	if err := SaveConfig(cfgPath, Config{
		ServerURL: normServer,
		AuthToken: token,
	}); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	if *jsonOut {
		return writeJSONLine(rt.Stdout, map[string]any{
			"server_url":         normServer,
			"config_path":        cfgPath,
			"version":            info.Version,
			"autonomous_enabled": info.IsAutonomousEnabled(),
		})
	}

	fmt.Fprintf(rt.Stdout, "Logged in to %s (version %s, autonomous=%t)\nConfig saved to %s\n",
		normServer, firstNonEmpty(info.Version, "unknown"), info.IsAutonomousEnabled(), cfgPath)
	return nil
}

func runOrca(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	if len(args) == 0 {
		return errUsage{msg: "usage: litchi orca init --project <slug-or-id> [--dir .] [--recipe-id open-litchi]"}
	}
	switch args[0] {
	case "init":
		return runOrcaInit(rt, args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(rt.Stdout, orcaUsageText)
		return nil
	default:
		return errUsage{msg: fmt.Sprintf("unknown `litchi orca` subcommand %q (expected `init`)", args[0])}
	}
}

func runOrcaInit(rt Runtime, args []string) error {
	fs := newFlagSet("litchi orca init", rt.Stderr)
	project := fs.String("project", "", "Project slug or ID (required)")
	dir := fs.String("dir", ".", "Repository directory to scaffold orca.yaml and .orca/")
	recipeID := fs.String("recipe-id", "open-litchi", "Orca environment recipe ID")
	recipeName := fs.String("name", "", "Display name for the Orca environment recipe")
	syncLocalAuth := fs.Bool("sync-local-auth", false, "Include --sync-local-auth in generated create/resume wrappers")
	forwardPorts := fs.Bool("forward-ports", false, "Include --forward-ports in generated create/resume wrappers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errUsage{msg: fmt.Sprintf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))}
	}

	res, err := InitOrcaWorkspace(OrcaInitOptions{
		Project:       *project,
		Dir:           *dir,
		RecipeID:      *recipeID,
		RecipeName:    *recipeName,
		SyncLocalAuth: *syncLocalAuth,
		ForwardPorts:  *forwardPorts,
	})
	if err != nil {
		return err
	}

	action := "Created"
	if res.Merged {
		action = "Updated"
	}
	fmt.Fprintf(rt.Stdout, "%s %s\n", action, res.OrcaYAMLPath)
	for _, p := range res.ScriptPaths {
		fmt.Fprintf(rt.Stdout, "Wrote %s (0755)\n", p)
	}
	return nil
}

func runEnv(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	if len(args) == 0 {
		return errUsage{msg: envUsageText}
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create":
		return runEnvCreate(ctx, rt, overrides, rest)
	case "suspend":
		return runEnvSuspend(ctx, rt, overrides, rest)
	case "resume":
		return runEnvResume(ctx, rt, overrides, rest)
	case "destroy":
		return runEnvDestroy(ctx, rt, overrides, rest)
	case "ssh-proxy":
		return runEnvSSHProxy(ctx, rt, overrides, rest)
	case "urls":
		return runEnvURLs(ctx, rt, overrides, rest)
	case "list", "ls":
		return runEnvList(ctx, rt, overrides, rest)
	case "-h", "--help", "help":
		fmt.Fprintln(rt.Stdout, envUsageText)
		return nil
	default:
		return errUsage{msg: fmt.Sprintf("unknown `litchi env` subcommand %q\n\n%s", sub, envUsageText)}
	}
}

func runEnvCreate(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env create", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	project := fs.String("project", "", "Project slug or ID")
	name := fs.String("name", "", "Environment display name")
	slug := fs.String("slug", "", "Custom DNS-safe environment slug (<= 57 chars)")
	var branches stringSliceFlag
	fs.Var(&branches, "branch", "Branch override (<branch> or <repo>=<branch>); repeatable")
	nodeID := fs.String("node", "", "Target node ID")
	externalID := fs.String("external-id", "", "Idempotency key (defaults to ORCA_VM_INSTANCE_ID or new UUID)")
	orcaJSON := fs.Bool("orca-json", false, "Emit strict Orca v2 JSON on stdout (logs to stderr)")
	forwardPorts := fs.Bool("forward-ports", false, "Emit collision-free SSH portForwards for service/preview ports")
	syncLocalAuth := fs.Bool("sync-local-auth", false, "Forward local CLI auth credentials transiently to VM tmpfs")
	publicPreviews := fs.Bool("public-previews", false, "Opt in to unauthenticated Review App previews (default false)")
	persistent := fs.Bool("persistent", false, "Disable automatic idle hibernation for this environment")
	waitTimeout := fs.Duration("wait-timeout", defaultWaitTimeout, "Maximum wait duration for environment readiness")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errUsage{msg: fmt.Sprintf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))}
	}

	if err := ValidateEnvSlug(strings.TrimSpace(*slug)); err != nil {
		return errUsage{msg: err.Error()}
	}

	client, cfg, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	homeDir, err := rt.HomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	keysDir, err := ResolveKeysDir(rt, overrides.ConfigPath)
	if err != nil {
		return err
	}

	orcaInstanceID := strings.TrimSpace(rt.Getenv("ORCA_VM_INSTANCE_ID"))
	extID := firstNonEmpty(*externalID, orcaInstanceID)
	if extID == "" {
		extID = uuid.NewString()
	}

	tmpKeyBase := "tmp-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	kp, err := GenerateEd25519Keypair(keysDir, tmpKeyBase)
	if err != nil {
		return fmt.Errorf("generate local SSH keypair: %w", err)
	}
	keyRenamed := false
	defer func() {
		if !keyRenamed {
			RemoveKeypair(keysDir, tmpKeyBase)
		}
	}()

	req := CreateEnvironmentRequest{
		Name:           firstNonEmpty(*name, rt.Getenv("ORCA_WORKSPACE_NAME")),
		Slug:           strings.TrimSpace(*slug),
		NodeID:         strings.TrimSpace(*nodeID),
		ExternalID:     extID,
		SSHPublicKeys:  []string{kp.PublicKeyAuthorized},
		PublicPreviews: *publicPreviews,
		Persistent:     *persistent,
		WaitReady:      false,
		AutoResume:     true,
	}

	projVal := firstNonEmpty(*project, rt.Getenv("LITCHI_PROJECT"))
	if projVal != "" {
		if _, parseErr := uuid.Parse(projVal); parseErr == nil {
			req.ProjectID = projVal
		} else {
			req.ProjectSlug = projVal
		}
	}

	orcaRepoURL := strings.TrimSpace(rt.Getenv("ORCA_REPO_URL"))
	orcaBranch := firstNonEmpty(rt.Getenv("ORCA_REPO_BRANCH"), rt.Getenv("ORCA_REPO_REF_HEAD"))
	req.BranchOverrides = buildBranchOverrides(branches, orcaRepoURL, orcaBranch)

	if *orcaJSON || orcaInstanceID != "" {
		req.LeaseOwnerType = "orca"
		req.LeaseOwnerID = extID
		req.LeaseMode = "shared"
	} else {
		req.LeaseOwnerType = "ssh"
		req.LeaseMode = "shared"
	}

	if *syncLocalAuth {
		authFiles, err := CollectLocalAuthFiles(homeDir, rt.Stderr)
		if err != nil {
			return fmt.Errorf("collect local auth files: %w", err)
		}
		if len(authFiles) > 0 {
			req.EphemeralRuntimeFiles = authFiles
			fmt.Fprintf(rt.Stderr, "litchi: forwarding %d local auth file(s) transiently to VM tmpfs\n", len(authFiles))
		} else {
			fmt.Fprintln(rt.Stderr, "litchi: --sync-local-auth set, but no local auth files were found")
		}
	}

	fmt.Fprintf(rt.Stderr, "litchi: creating environment (external_id=%s)...\n", extID)
	createRes, err := client.CreateEnvironment(ctx, req)
	if err != nil {
		return fmt.Errorf("create environment: %w", err)
	}

	env := createRes.Environment
	previews := createRes.Previews
	services := createRes.Services

	if env.ID == "" {
		return errors.New("server returned empty environment id")
	}

	if createRes.StatusCode == 202 || env.State == "creating" || env.State == "resuming" {
		fmt.Fprintf(rt.Stderr, "litchi: waiting for environment %s to become ready...\n", env.ID)
		waitCtx, waitCancel := context.WithTimeout(ctx, *waitTimeout)
		readyEnv, waitErr := client.WaitEnvironmentReady(waitCtx, env.ID, rt.Stderr)
		waitCancel()
		if waitErr != nil {
			return waitErr
		}
		if readyEnv != nil && readyEnv.ID != "" {
			env = *readyEnv
		}
		// If we joined an already-creating environment (status 200), ensure our fresh
		// local public key is appended now that the VM is running.
		if createRes.StatusCode == 200 {
			if kErr := client.AddSSHKeys(ctx, env.ID, []string{kp.PublicKeyAuthorized}); kErr != nil {
				fmt.Fprintf(rt.Stderr, "litchi: warning: could not sync local SSH key to reused environment %s: %v\n", env.ID, kErr)
			}
		}
	}

	// Enrich with full detail & connection info when needed for known_hosts / Orca JSON.
	if detail, err := client.GetEnvironment(ctx, env.ID); err == nil && detail != nil {
		if detail.Environment.ID != "" {
			env = mergeEnvironment(env, detail.Environment)
		}
		if len(detail.Previews) > 0 {
			previews = detail.Previews
		}
		if len(detail.Services) > 0 {
			services = detail.Services
		}
	}
	conn, _ := client.GetConnection(ctx, env.ID)
	if len(previews) == 0 && conn != nil {
		previews = conn.Previews
	}

	keyBase := SanitizeKeyBase(env.Slug, env.ID)
	kp, err = RenameKeypair(kp, keysDir, keyBase)
	if err != nil {
		return fmt.Errorf("finalize SSH keypair: %w", err)
	}
	keyRenamed = true

	sshHost := ResolveSSHHost(env, conn)
	hostPubKey := ResolveSSHHostPublicKey(env, conn)
	knownHostsPath := DefaultKnownHostsPath(homeDir)
	if hostPubKey != "" {
		if err := PinKnownHost(knownHostsPath, sshHost, hostPubKey); err != nil {
			return fmt.Errorf("pin %s in %s: %w", sshHost, knownHostsPath, err)
		}
	} else {
		fmt.Fprintf(rt.Stderr, "litchi: warning: server did not provide ssh_host_public_key; %s was not pinned in known_hosts\n", sshHost)
	}

	if *orcaJSON {
		exePath, exeErr := rt.ExecutablePath()
		if exeErr != nil {
			exePath = "litchi"
		}
		res, err := BuildOrcaRecipeResult(OrcaBuildOptions{
			Environment:   env,
			Connection:    conn,
			Previews:      previews,
			Services:      services,
			IdentityFile:  kp.PrivateKeyPath,
			Executable:    exePath,
			ServerURL:     cfg.ServerURL,
			OrcaRepoURL:   orcaRepoURL,
			SchemaVersion: ResolveOrcaSchemaVersion(rt.Getenv),
			ForwardPorts:  *forwardPorts,
			PortProber:    rt.PortProber,
		})
		if err != nil {
			return err
		}
		return writeJSONLine(rt.Stdout, res)
	}

	fmt.Fprintf(rt.Stdout, "Environment ready: %s (slug=%s, state=%s)\n", env.ID, firstNonEmpty(env.Slug, "-"), firstNonEmpty(env.State, "running"))
	fmt.Fprintf(rt.Stdout, "SSH: litchi ssh %s\n", firstNonEmpty(env.Slug, env.ID))
	for _, p := range previews {
		fmt.Fprintf(rt.Stdout, "Preview (%s:%d): %s\n", p.Name, p.EffectivePort(), firstNonEmpty(p.URL, p.FallbackURL))
	}
	return nil
}

func runEnvSuspend(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env suspend", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	envFlag := fs.String("env", "", "Environment ID or slug")
	force := fs.Bool("force", false, "Force hibernation even if an exclusive lease is active")
	posID, _, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}

	payload, err := ReadOrcaLifecyclePayload(rt.Stdin)
	if err != nil {
		return err
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	envID, _, err := resolveTargetEnvID(ctx, rt, client, firstNonEmpty(*envFlag, posID), payload)
	if err != nil {
		return err
	}

	fmt.Fprintf(rt.Stderr, "litchi: suspending environment %s...\n", envID)
	if _, err := client.HibernateEnvironment(ctx, envID, *force); err != nil {
		if IsLeased(err) {
			fmt.Fprintf(rt.Stderr, "litchi: environment %s holds an exclusive lease; retry with --force to stop the active run and hibernate\n", envID)
		}
		return fmt.Errorf("suspend environment %s: %w", envID, err)
	}

	fmt.Fprintln(rt.Stdout, "{}")
	return nil
}

func runEnvResume(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env resume", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	envFlag := fs.String("env", "", "Environment ID or slug")
	orcaJSON := fs.Bool("orca-json", false, "Emit strict Orca v2 JSON on stdout")
	forwardPorts := fs.Bool("forward-ports", false, "Emit collision-free SSH portForwards for service/preview ports")
	syncLocalAuth := fs.Bool("sync-local-auth", false, "Re-send local CLI auth credentials transiently to VM tmpfs")
	waitTimeout := fs.Duration("wait-timeout", defaultWaitTimeout, "Maximum wait duration for resume readiness")
	posID, _, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}

	payload, err := ReadOrcaLifecyclePayload(rt.Stdin)
	if err != nil {
		return err
	}

	client, cfg, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	envID, _, err := resolveTargetEnvID(ctx, rt, client, firstNonEmpty(*envFlag, posID), payload)
	if err != nil {
		return err
	}

	homeDir, err := rt.HomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	keysDir, err := ResolveKeysDir(rt, overrides.ConfigPath)
	if err != nil {
		return err
	}

	tmpKeyBase := "tmp-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	kp, err := GenerateEd25519Keypair(keysDir, tmpKeyBase)
	if err != nil {
		return fmt.Errorf("generate local SSH keypair: %w", err)
	}
	keyRenamed := false
	defer func() {
		if !keyRenamed {
			RemoveKeypair(keysDir, tmpKeyBase)
		}
	}()

	req := ResumeEnvironmentRequest{
		SSHPublicKeys: []string{kp.PublicKeyAuthorized},
		WaitReady:     true,
	}
	if *syncLocalAuth {
		authFiles, err := CollectLocalAuthFiles(homeDir, rt.Stderr)
		if err != nil {
			return fmt.Errorf("collect local auth files: %w", err)
		}
		if len(authFiles) > 0 {
			req.EphemeralRuntimeFiles = authFiles
			fmt.Fprintf(rt.Stderr, "litchi: re-forwarding %d local auth file(s) transiently to VM tmpfs\n", len(authFiles))
		}
	}

	fmt.Fprintf(rt.Stderr, "litchi: resuming environment %s...\n", envID)
	resumeRes, err := client.ResumeEnvironment(ctx, envID, req)
	if err != nil {
		return fmt.Errorf("resume environment %s: %w", envID, err)
	}

	env := resumeRes.Environment
	if env.ID == "" {
		env.ID = envID
	}
	previews := resumeRes.Previews
	services := resumeRes.Services

	if resumeRes.StatusCode == 202 || env.State == "creating" || env.State == "resuming" {
		fmt.Fprintf(rt.Stderr, "litchi: waiting for environment %s to resume...\n", env.ID)
		waitCtx, waitCancel := context.WithTimeout(ctx, *waitTimeout)
		readyEnv, waitErr := client.WaitEnvironmentReady(waitCtx, env.ID, rt.Stderr)
		waitCancel()
		if waitErr != nil {
			return waitErr
		}
		if readyEnv != nil && readyEnv.ID != "" {
			env = *readyEnv
		}
	}

	if detail, err := client.GetEnvironment(ctx, env.ID); err == nil && detail != nil {
		if detail.Environment.ID != "" {
			env = mergeEnvironment(env, detail.Environment)
		}
		if len(detail.Previews) > 0 {
			previews = detail.Previews
		}
		if len(detail.Services) > 0 {
			services = detail.Services
		}
	}
	conn, _ := client.GetConnection(ctx, env.ID)
	if len(previews) == 0 && conn != nil {
		previews = conn.Previews
	}

	keyBase := SanitizeKeyBase(env.Slug, env.ID)
	kp, err = RenameKeypair(kp, keysDir, keyBase)
	if err != nil {
		return fmt.Errorf("finalize SSH keypair: %w", err)
	}
	keyRenamed = true

	sshHost := ResolveSSHHost(env, conn)
	hostPubKey := ResolveSSHHostPublicKey(env, conn)
	knownHostsPath := DefaultKnownHostsPath(homeDir)
	if hostPubKey != "" {
		if err := PinKnownHost(knownHostsPath, sshHost, hostPubKey); err != nil {
			return fmt.Errorf("update %s in %s: %w", sshHost, knownHostsPath, err)
		}
	} else {
		fmt.Fprintf(rt.Stderr, "litchi: warning: server did not return refreshed ssh_host_public_key for %s\n", sshHost)
	}

	emitOrca := *orcaJSON || payload != nil
	if emitOrca {
		exePath, exeErr := rt.ExecutablePath()
		if exeErr != nil {
			exePath = "litchi"
		}
		res, err := BuildOrcaRecipeResult(OrcaBuildOptions{
			Environment:   env,
			Connection:    conn,
			Previews:      previews,
			Services:      services,
			IdentityFile:  kp.PrivateKeyPath,
			Executable:    exePath,
			ServerURL:     cfg.ServerURL,
			OrcaRepoURL:   strings.TrimSpace(rt.Getenv("ORCA_REPO_URL")),
			SchemaVersion: ResolveOrcaSchemaVersion(rt.Getenv),
			ForwardPorts:  *forwardPorts,
			PortProber:    rt.PortProber,
		})
		if err != nil {
			return err
		}
		return writeJSONLine(rt.Stdout, res)
	}

	fmt.Fprintf(rt.Stdout, "Environment resumed: %s (slug=%s, state=%s)\n", env.ID, firstNonEmpty(env.Slug, "-"), firstNonEmpty(env.State, "running"))
	return nil
}

func runEnvDestroy(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env destroy", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	envFlag := fs.String("env", "", "Environment ID or slug")
	force := fs.Bool("force", false, "Force destroy even if an exclusive lease is active")
	posID, _, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}

	payload, err := ReadOrcaLifecyclePayload(rt.Stdin)
	if err != nil {
		return err
	}

	var hintSlug, hintHost, hintIdentity string
	if payload != nil && payload.RecipeResult != nil {
		hintHost = strings.TrimSpace(payload.RecipeResult.Connection.Target.Host)
		hintIdentity = strings.TrimSpace(payload.RecipeResult.Connection.Target.IdentityFile)
		if payload.RecipeResult.UserData != nil {
			ud := payload.RecipeResult.UserData
			hintSlug = firstNonEmpty(hintSlug, ud.Slug)
			hintHost = firstNonEmpty(hintHost, ud.SSHHost)
			hintIdentity = firstNonEmpty(hintIdentity, ud.IdentityFile)
		}
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	homeDir, _ := rt.HomeDir()
	keysDir, _ := ResolveKeysDir(rt, overrides.ConfigPath)

	envID, lookedUpEnv, resolveErr := resolveTargetEnvID(ctx, rt, client, firstNonEmpty(*envFlag, posID), payload)
	if resolveErr != nil {
		if IsNotFound(resolveErr) {
			fmt.Fprintf(rt.Stderr, "litchi: environment not found on server; cleaning up local artifacts idempotently\n")
			cleanupLocalEnvSSH(homeDir, keysDir, "", hintSlug, hintHost, hintIdentity, rt.Stderr)
			fmt.Fprintln(rt.Stdout, "{}")
			return nil
		}
		return resolveErr
	}

	if lookedUpEnv != nil {
		hintSlug = firstNonEmpty(lookedUpEnv.Slug, hintSlug)
		if hintHost == "" && lookedUpEnv.Slug != "" {
			hintHost = ResolveSSHHost(*lookedUpEnv, nil)
		}
	} else if hintSlug == "" || hintHost == "" {
		// Best-effort lookup prior to DELETE so we know slug/host for local SSH cleanup.
		if detail, err := client.GetEnvironment(ctx, envID); err == nil && detail != nil {
			hintSlug = firstNonEmpty(detail.Environment.Slug, hintSlug)
			if hintHost == "" {
				hintHost = ResolveSSHHost(detail.Environment, nil)
			}
		}
	}

	fmt.Fprintf(rt.Stderr, "litchi: destroying environment %s...\n", envID)
	if err := client.DeleteEnvironment(ctx, envID, *force); err != nil {
		if IsNotFound(err) {
			fmt.Fprintf(rt.Stderr, "litchi: environment %s already absent (404); cleaning up local artifacts\n", envID)
		} else {
			if IsLeased(err) {
				fmt.Fprintf(rt.Stderr, "litchi: environment %s holds an exclusive lease; retry with --force to terminate active run and destroy\n", envID)
			}
			return fmt.Errorf("destroy environment %s: %w", envID, err)
		}
	}

	cleanupLocalEnvSSH(homeDir, keysDir, envID, hintSlug, hintHost, hintIdentity, rt.Stderr)
	fmt.Fprintln(rt.Stdout, "{}")
	return nil
}

func cleanupLocalEnvSSH(homeDir, keysDir, envID, slug, sshHost, identityFile string, warnOut io.Writer) {
	if keysDir != "" {
		if slug != "" {
			RemoveKeypair(keysDir, SanitizeKeyBase(slug, ""))
		}
		if envID != "" {
			RemoveKeypair(keysDir, SanitizeKeyBase("", envID))
		}
		if identityFile != "" {
			RemoveManagedKeyFile(keysDir, identityFile)
		}
	}
	if homeDir != "" {
		knownHosts := DefaultKnownHostsPath(homeDir)
		hostsToRemove := make([]string, 0, 2)
		if sshHost != "" {
			hostsToRemove = append(hostsToRemove, sshHost)
		}
		if slug != "" {
			candidate := slug + ".litchi.internal"
			if !strings.EqualFold(candidate, sshHost) {
				hostsToRemove = append(hostsToRemove, candidate)
			}
		}
		for _, h := range hostsToRemove {
			if err := RemoveKnownHost(knownHosts, h); err != nil && warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: failed to remove %s from known_hosts: %v\n", h, err)
			}
		}
	}
}

func runEnvSSHProxy(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env ssh-proxy", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	envFlag := fs.String("env", "", "Environment ID or slug (required)")
	port := fs.Int("port", DefaultSSHPort, "VM loopback TCP port (default 22)")
	autoResume := fs.Bool("auto-resume", false, "Automatically resume hibernated environment on 409 conflict")
	posID, _, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}

	envID := firstNonEmpty(*envFlag, posID)
	if envID == "" {
		return errUsage{msg: "usage: litchi env ssh-proxy --env <id> [--port 22] [--auto-resume]"}
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	return RunSSHProxy(ctx, rt, client, SSHProxyOptions{
		EnvID:      envID,
		Port:       *port,
		AutoResume: *autoResume,
		Overrides:  overrides,
	})
}

func runEnvURLs(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env urls", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	envFlag := fs.String("env", "", "Environment ID or slug")
	jsonOut := fs.Bool("json", false, "Output URLs as JSON")
	auth := fs.Bool("auth", false, "Mint signed single-use auth URLs via POST .../previews/{pid}/auth-url")
	posID, _, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}

	var payload *OrcaLifecyclePayload
	if firstNonEmpty(*envFlag, posID) == "" {
		var err error
		payload, err = ReadOrcaLifecyclePayload(rt.Stdin)
		if err != nil {
			return err
		}
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	envID, _, err := resolveTargetEnvID(ctx, rt, client, firstNonEmpty(*envFlag, posID), payload)
	if err != nil {
		return err
	}

	previews, err := client.ListPreviews(ctx, envID)
	if err != nil {
		// Fall back to GET /api/v1/environments/{id} detail payload if /previews is unavailable.
		detail, detailErr := client.GetEnvironment(ctx, envID)
		if detailErr != nil {
			return fmt.Errorf("list previews for %s: %w", envID, err)
		}
		previews = detail.Previews
	}

	if *auth {
		for i := range previews {
			if previews[i].ID == "" {
				continue
			}
			authResp, err := client.MintPreviewAuthURL(ctx, envID, previews[i].ID)
			if err != nil {
				return fmt.Errorf("mint auth-url for preview %s (%s): %w", previews[i].Name, previews[i].ID, err)
			}
			previews[i].AuthURL = authResp.EffectiveURL()
		}
	}

	if *jsonOut {
		if previews == nil {
			previews = []Preview{}
		}
		return writeJSONLine(rt.Stdout, previews)
	}

	if len(previews) == 0 {
		fmt.Fprintf(rt.Stdout, "No preview URLs registered for environment %s.\n", envID)
		return nil
	}

	tw := tabwriter.NewWriter(rt.Stdout, 0, 4, 2, ' ', 0)
	if *auth {
		fmt.Fprintln(tw, "NAME\tPORT\tURL\tAUTH_URL")
		for _, p := range previews {
			fb := p.EffectiveFallbackURL(client.BaseURL())
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n",
				firstNonEmpty(p.Name, "-"),
				p.EffectivePort(),
				firstNonEmpty(p.URL, fb, "-"),
				firstNonEmpty(p.AuthURL, "-"),
			)
		}
	} else {
		fmt.Fprintln(tw, "NAME\tPORT\tURL\tFALLBACK_URL")
		for _, p := range previews {
			fb := p.EffectiveFallbackURL(client.BaseURL())
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n",
				firstNonEmpty(p.Name, "-"),
				p.EffectivePort(),
				firstNonEmpty(p.URL, fb, "-"),
				firstNonEmpty(fb, "-"),
			)
		}
	}
	return tw.Flush()
}

func runEnvList(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi env list", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	project := fs.String("project", "", "Filter by project ID")
	state := fs.String("state", "", "Filter by environment state")
	includeDestroyed := fs.Bool("include-destroyed", false, "Include destroyed environments")
	jsonOut := fs.Bool("json", false, "Output environments as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errUsage{msg: fmt.Sprintf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))}
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	envs, err := client.ListEnvironments(ctx, *project, *state, *includeDestroyed)
	if err != nil {
		return fmt.Errorf("list environments: %w", err)
	}

	if *jsonOut {
		if envs == nil {
			envs = []Environment{}
		}
		return writeJSONLine(rt.Stdout, envs)
	}

	if len(envs) == 0 {
		fmt.Fprintln(rt.Stdout, "No environments found.")
		return nil
	}

	tw := tabwriter.NewWriter(rt.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSLUG\tNAME\tSTATE\tNODE\tCREATED")
	for _, e := range envs {
		created := "-"
		if e.CreatedAt != nil && !e.CreatedAt.IsZero() {
			created = e.CreatedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			e.ID,
			firstNonEmpty(e.Slug, "-"),
			firstNonEmpty(e.Name, "-"),
			firstNonEmpty(e.State, "-"),
			firstNonEmpty(e.NodeID, "-"),
			created,
		)
	}
	return tw.Flush()
}

func runSSHCommand(ctx context.Context, rt Runtime, overrides ConfigOverrides, args []string) error {
	fs := newFlagSet("litchi ssh", rt.Stderr)
	registerGlobalFlags(fs, &overrides)
	port := fs.Int("port", 0, "VM SSH port (defaults to environment port or 22)")
	user := fs.String("user", "", "SSH username (defaults to environment user or litchi)")
	autoResume := fs.Bool("auto-resume", false, "Automatically resume hibernated environment")
	envID, extra, err := parseFlagsWithOptionalPositional(fs, args)
	if err != nil {
		return err
	}
	if envID == "" {
		return errUsage{msg: "usage: litchi ssh <env-id-or-slug> [--port 22] [--user litchi] [--auto-resume] [-- <ssh-args...>]"}
	}

	client, _, err := requireConfiguredClient(rt, overrides)
	if err != nil {
		return err
	}

	return RunInteractiveSSH(ctx, rt, client, InteractiveSSHOptions{
		EnvID:      envID,
		Port:       *port,
		User:       *user,
		AutoResume: *autoResume,
		ExtraArgs:  extra,
		Overrides:  overrides,
	})
}

func resolveTargetEnvID(ctx context.Context, rt Runtime, client *Client, explicit string, payload *OrcaLifecyclePayload) (string, *Environment, error) {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit), nil, nil
	}
	if payload != nil && payload.RecipeResult != nil && payload.RecipeResult.UserData != nil {
		if id := strings.TrimSpace(payload.RecipeResult.UserData.EnvironmentID); id != "" {
			return id, nil, nil
		}
	}

	var extID string
	if payload != nil {
		extID = strings.TrimSpace(payload.InstanceID)
	}
	if extID == "" {
		extID = strings.TrimSpace(rt.Getenv("ORCA_VM_INSTANCE_ID"))
	}
	if extID == "" {
		return "", nil, errUsage{msg: "missing target environment: specify --env <id>, pipe Orca lifecycle JSON on stdin, or set ORCA_VM_INSTANCE_ID"}
	}

	detail, err := client.GetEnvironmentByExternalID(ctx, extID)
	if err != nil {
		return "", nil, fmt.Errorf("resolve environment by external_id %q: %w", extID, err)
	}
	if detail == nil || strings.TrimSpace(detail.Environment.ID) == "" {
		return "", nil, &APIError{StatusCode: 404, Message: "environment not found for external_id " + extID}
	}
	return detail.Environment.ID, &detail.Environment, nil
}

func buildBranchOverrides(flags []string, orcaRepoURL, orcaBranch string) map[string]string {
	overrides := make(map[string]string)
	bareBranch := ""

	for _, entry := range flags {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if eq := strings.Index(entry, "="); eq > 0 {
			repo := strings.TrimSpace(entry[:eq])
			branch := strings.TrimSpace(entry[eq+1:])
			if repo != "" && branch != "" {
				overrides[repo] = branch
			}
		} else {
			bareBranch = entry
		}
	}

	if bareBranch == "" {
		bareBranch = strings.TrimSpace(orcaBranch)
	}
	if bareBranch != "" {
		if repoName := RepoNameFromGitURL(orcaRepoURL); repoName != "" {
			if _, exists := overrides[repoName]; !exists {
				overrides[repoName] = bareBranch
			}
		} else if _, exists := overrides["*"]; !exists {
			overrides["*"] = bareBranch
		}
	}

	if len(overrides) == 0 {
		return nil
	}
	return overrides
}

func mergeEnvironment(base, fresh Environment) Environment {
	if fresh.ID == "" {
		fresh.ID = base.ID
	}
	if fresh.Slug == "" {
		fresh.Slug = base.Slug
	}
	if fresh.Name == "" {
		fresh.Name = base.Name
	}
	if fresh.ProjectID == "" {
		fresh.ProjectID = base.ProjectID
	}
	if fresh.SSHHost == "" {
		fresh.SSHHost = base.SSHHost
	}
	if fresh.SSHUser == "" {
		fresh.SSHUser = base.SSHUser
	}
	if fresh.SSHPort == 0 {
		fresh.SSHPort = base.SSHPort
	}
	if fresh.SSHHostPublicKey == "" {
		fresh.SSHHostPublicKey = base.SSHHostPublicKey
	}
	if fresh.WorkspaceRoot == "" {
		fresh.WorkspaceRoot = base.WorkspaceRoot
	}
	if fresh.ProjectRoot == "" {
		fresh.ProjectRoot = base.ProjectRoot
	}
	if fresh.OrcaRoot == "" {
		fresh.OrcaRoot = base.OrcaRoot
	}
	if len(fresh.Repos) == 0 {
		fresh.Repos = base.Repos
	}
	return fresh
}

func writeJSONLine(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// parseFlagsWithOptionalPositional allows either `<id> [flags] [-- extra...]`
// or `[flags] <id> [-- extra...]` so users can pass flags after a positional env ID.
func parseFlagsWithOptionalPositional(fs *flag.FlagSet, args []string) (pos string, trailing []string, err error) {
	before := args
	var afterDash []string
	for i, a := range args {
		if a == "--" {
			before = args[:i]
			afterDash = args[i+1:]
			break
		}
	}

	if len(before) > 0 && !strings.HasPrefix(before[0], "-") {
		pos = strings.TrimSpace(before[0])
		if err := fs.Parse(before[1:]); err != nil {
			return "", nil, err
		}
		trailing = append(trailing, fs.Args()...)
		trailing = append(trailing, afterDash...)
		return pos, trailing, nil
	}

	if err := fs.Parse(before); err != nil {
		return "", nil, err
	}
	rem := fs.Args()
	if len(rem) > 0 {
		pos = strings.TrimSpace(rem[0])
		trailing = append(trailing, rem[1:]...)
		trailing = append(trailing, afterDash...)
		return pos, trailing, nil
	}
	if len(afterDash) > 0 {
		pos = strings.TrimSpace(afterDash[0])
		trailing = append(trailing, afterDash[1:]...)
	}
	return pos, trailing, nil
}
