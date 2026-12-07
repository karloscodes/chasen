package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/karloscodes/chasen/protocol"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// appFile is chasen.yml in the app directory. Every field is optional.
type appFile struct {
	Name string `yaml:"name"`
	// Server names the server of this app, when you have more than one:
	// root@203.0.113.5, or a base domain like example.com.
	Server string `yaml:"server"`
	// Image is the image of the app in a registry, without a tag:
	// ghcr.io/you/shop. The tag is the git commit, or --tag.
	Image string `yaml:"image"`
	// Registry is the login for a private image. Password is the name of a
	// secret, not its value.
	Registry struct {
		Username string `yaml:"username"`
		Password string `yaml:"password"`
	} `yaml:"registry"`
	Env            map[string]string `yaml:"env"`
	Secrets        []string          `yaml:"secrets"`
	SecretsCommand string            `yaml:"secrets_command"`

	// Overrides of the standard. Without them, the port and the volumes come
	// from the image, and the health path is /up.
	// Backup is false for an app whose data needs no backup: a demo that
	// makes its data again at each start. Without the key, the app is backed up.
	Backup *bool `yaml:"backup"`
	// ReplicaEvery is how often the live replica uploads the changes of this
	// app: 1s to 30m. Without the key, the interval of the server.
	ReplicaEvery string `yaml:"replica_every"`

	// Cron is the commands that the server runs in the container on a
	// schedule, in UTC.
	Cron []protocol.CronJob `yaml:"cron"`
	// Jobs is the command of a second container for the jobs of the app,
	// like the job role of Kamal: bin/jobs.
	Jobs string `yaml:"jobs"`

	// Private puts the app on an address of the server, not on the
	// internet: true is 127.0.0.1, or the address of the server in a VPN.
	Private privateValue `yaml:"private"`

	Port          int      `yaml:"port"`
	Memory        string   `yaml:"memory"`
	Health        string   `yaml:"health"`
	HealthTimeout int      `yaml:"health_timeout"`
	Volumes       []string `yaml:"volumes"`
}

// errUnauthorized means the server refused the token.
var errUnauthorized = errors.New("the server does not accept the token. " + howToLogin)

// appFlag is the app from `-a <app>`. It replaces the app of the directory,
// for an addon or for an app whose directory you are not in.
var appFlag string

// tagFlag is the image tag from `--tag <tag>`. It replaces the git commit.
var tagFlag string

// domainFlag is the domain from `deploy --domain <domain>`: the domain of an
// app at its first deploy.
var domainFlag string

// serverFlag is the server of a command, from `--server root@203.0.113.5`,
// or a base domain like example.com. It wins over `server:` in chasen.yml.
var serverFlag string

// autoUpdateFlag is `--auto-update` (true) or `--no-auto-update` (false):
// the server deploys the newest image of the tag each night. nil keeps what
// the app has.
var autoUpdateFlag *bool

// privateFlag is the address of `--private` (127.0.0.1) or
// `--private=10.8.0.1`: the app is not on the internet. Empty says nothing,
// and the app keeps what it has.
var privateFlag string

// jsonFlag is `overview --json`: every server with its apps, as JSON.
var jsonFlag bool

// watchFlag is `overview --watch`: the JSON of --json again and again, one
// line each time, on connections that stay open.
var watchFlag bool

// waybarFlag is `alerts --waybar`: the alerts of every server, as the JSON
// of a Waybar module.
var waybarFlag bool

func runClient(args []string) error {
options:
	for i := 0; i < len(args); i++ {
		hasValue := i+1 < len(args) && !strings.HasPrefix(args[i+1], "-")
		switch {
		case args[i] == "run" || args[i] == "bucket":
			// The words after run are a command for the container, with its
			// own options: chasen run ls -la. The options of bucket are for
			// the server.
			break options
		case (args[i] == "-a" || args[i] == "--app") && hasValue:
			appFlag = args[i+1]
		case args[i] == "--tag" && hasValue:
			tagFlag = args[i+1]
		case args[i] == "--server" && hasValue:
			serverFlag = args[i+1]
		case args[i] == "--domain" && hasValue:
			domainFlag = strings.ToLower(args[i+1])
		case args[i] == "--json" && len(args) > 0 && args[0] == "overview":
			jsonFlag = true
			args = slices.Delete(args, i, i+1)
			i--
			continue
		case args[i] == "--watch" && len(args) > 0 && args[0] == "overview":
			watchFlag = true
			args = slices.Delete(args, i, i+1)
			i--
			continue
		case args[i] == "--auto-update" || args[i] == "--no-auto-update":
			on := args[i] == "--auto-update"
			autoUpdateFlag = &on
			args = slices.Delete(args, i, i+1)
			i--
			continue
		case args[i] == "--private" || strings.HasPrefix(args[i], "--private="):
			// No value after a space: the word after --private is the image
			// or the server, never the address.
			privateFlag = cmp.Or(strings.TrimPrefix(strings.TrimPrefix(args[i], "--private"), "="), protocol.DefaultPrivate)
			args = slices.Delete(args, i, i+1)
			i--
			continue
		case args[i] == "--waybar":
			waybarFlag = true
			args = slices.Delete(args, i, i+1)
			i--
			continue
		case strings.HasPrefix(args[i], "-"):
			return fmt.Errorf("unknown option %s, or it has no value\n\n%s", args[i], usage)
		default:
			continue
		}
		args = slices.Delete(args, i, i+2)
		i--
	}
	if len(args) == 0 {
		return errors.New(usage)
	}

	switch args[0] {
	case "alerts":
		// The module of the top bar asks every server, with no current one.
		if waybarFlag {
			return waybarAlerts(os.Stdout)
		}
	case "overview":
		if watchFlag {
			return watchOverview(os.Stdin, os.Stdout)
		}
		if jsonFlag {
			return overviewAll(os.Stdout)
		}
	case "add":
		return addServer(args[1:])
	case "servers":
		return listServers()
	case "secrets":
		return secretsCommand(args[1:])
	case "use":
		return useServer(args[1:])
	}
	// chasen.yml can name the server of the app.
	app, err := loadAppFile()
	if err != nil {
		return err
	}
	// `chasen deploy --server root@203.0.113.5` names the server of the
	// deploy. The first time, that is all it takes: the server gets Chasen,
	// this computer gets its login, and the app goes live.
	// `chasen deploy ghcr.io/you/app --domain chat.example.com` deploys that
	// image, with nothing of this directory. The forms of v0.10 still work,
	// and the docs no longer show them: the server as a word with @, and the
	// domain as a word with no @ after the image.
	login := func() (credentials, error) { return loadCredentials(cmp.Or(serverFlag, app.Server)) }
	if args[0] == "deploy" {
		server, image, domain := "", "", ""
		if i := slices.IndexFunc(args[1:], isImageRef); i >= 0 {
			image = args[1+i]
			args = slices.Delete(args, 1+i, 2+i)
		}
		for _, arg := range args[1:] {
			switch {
			case image != "" && domain == "" && !isServer(arg):
				domain = arg
			case server == "" && (image == "" || isServer(arg)):
				server = arg
			default:
				return errors.New("usage: chasen deploy [<image>] [--server <user>@<host>] [--domain <domain>] [--tag <tag>]")
			}
		}
		args = args[:1]
		if image != "" {
			args = append(args, image)
			app.Server = "" // the server of chasen.yml is for the app of this directory
		}
		if domain != "" {
			domainFlag = strings.ToLower(domain)
		}
		if server != "" && serverFlag != "" && server != serverFlag {
			return fmt.Errorf("two servers: %s and --server %s. Name one", server, serverFlag)
		}
		if server = cmp.Or(serverFlag, server); server != "" {
			login = func() (credentials, error) { return serverLogin(server) }
		}
	}
	creds, err := login()
	if err != nil {
		return err
	}
	err = runCommand(creds, args)
	// The saved login is not valid any more: log in again, then run the command again.
	if errors.Is(err, errUnauthorized) && os.Getenv("CHASEN_TOKEN") == "" {
		if err := connect(creds.URL); err != nil {
			return err
		}
		if creds, err = login(); err != nil {
			return err
		}
		return runCommand(creds, args)
	}
	return err
}

func runCommand(creds credentials, args []string) error {
	switch cmd := args[0]; cmd {
	case "list", "load", "alerts", "overview":
		return remote(creds, nil, os.Stdout, cmd)
	case "bucket":
		return bucket(creds, args[1:])
	case "deploy", "check":
		if len(args) == 2 && cmd == "deploy" {
			return deployRelease(creds, args[1])
		}
		app, err := loadAppFile()
		if err != nil {
			return err
		}
		return deploy(creds, app, cmd)
	case "enable":
		if len(args) < 2 {
			return errors.New("usage: chasen enable fusionaly|formlander|lognorth [domain]")
		}
		return remote(creds, nil, os.Stdout, args...)
	case "run":
		if len(args) < 2 {
			return errors.New("usage: chasen run <command> [arguments]. For example: chasen run bin/rails db:migrate")
		}
	case "rollback":
		app, err := loadAppFile()
		if err != nil {
			return err
		}
		if len(args) > 1 && !takesVersion(creds, app.Name) {
			return errors.New("this server goes back one version only, until its next update: chasen rollback, with no version")
		}
		return remote(creds, nil, os.Stdout, append([]string{"rollback", app.Name}, args[1:]...)...)
	case "restart":
		// Start the app again with the env and the secrets of chasen.yml, from the image it has.
		app, err := loadAppFile()
		if err != nil {
			return err
		}
		return restart(creds, app)
	case "logout":
		// Tell the server to forget this login, then forget it here.
		if err := remote(creds, nil, io.Discard, protocol.Logout); err != nil && !errors.Is(err, errUnauthorized) {
			return err
		}
		saved := loadLogins()
		delete(saved.Tokens, creds.URL)
		// Another login becomes the current one: the first by name.
		saved.Current = ""
		if rest := slices.Sorted(maps.Keys(saved.Tokens)); len(rest) > 0 {
			saved.Current = rest[0]
		}
		fmt.Println("Logged out of", creds.URL)
		return saved.save()
	}
	switch args[0] {
	case "ssh", "download":
		app, err := loadAppFile()
		if err != nil {
			return err
		}
		if args[0] == "ssh" && len(args) == 1 {
			return shell(creds, app.Name)
		}
		if args[0] == "download" && len(args) <= 2 {
			return downloadBackup(creds, app.Name, strings.Join(args[1:], ""))
		}
		return errors.New("usage: chasen ssh, or chasen download [backup]")
	}
	// Every other command of the protocol runs on the server, for the app of this directory.
	if !slices.Contains(protocol.Commands, args[0]) {
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
	app, err := loadAppFile()
	if err != nil {
		return err
	}
	if err := remote(creds, nil, os.Stdout, append([]string{args[0], app.Name}, args[1:]...)...); err != nil {
		return err
	}
	// A new domain: say whether it reaches the app yet.
	if len(args) == 3 && args[0] == "domains" && args[1] == "add" {
		checkAddresses(os.Stdout, appURLs("  https://"+strings.ToLower(args[2])+"\n"))
	}
	return nil
}

// takesVersion reports a server whose rollback takes a version. A server from
// before ignores the version and starts the one before, so the CLI asks
// first: the status of a newer server lists what it keeps, even none.
func takesVersion(creds credentials, app string) bool {
	var status strings.Builder
	if err := remote(creds, nil, &status, "status", app); err != nil {
		return false
	}
	return len(statusValues(cleanLines(status.String()), "Kept")) > 0
}

// isImageRef reports a word after deploy that names an image, not a server:
// it has a slash, like ghcr.io/you/app or you/app. A server is root@host,
// a domain, or an address with :// in it.
func isImageRef(word string) bool {
	slash := strings.Index(word, "/")
	return slash > 0 && !strings.Contains(word, "://") && !strings.Contains(word[:slash], "@")
}

// isServer reports a word that names a server: root@203.0.113.5, or an
// address with :// in it. A plain domain names a server too, but not
// after an image: there it is the domain of the app.
func isServer(word string) bool {
	return strings.Contains(word, "@") || strings.Contains(word, "://")
}

func loadAppFile() (appFile, error) {
	var app appFile
	data, err := os.ReadFile("chasen.yml")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return app, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&app); err != nil && err != io.EOF {
		return app, appFileError(err)
	}
	if appFlag != "" {
		app.Name = appFlag
	}
	if app.Name == "" {
		wd, err := os.Getwd()
		if err != nil {
			return app, err
		}
		app.Name = strings.ToLower(filepath.Base(wd))
	}
	return app, nil
}

// unknownKey matches what the YAML decoder says for a key that appFile does not have.
var unknownKey = regexp.MustCompile(`line (\d+): field (\S+) not found in type \S+`)

// appFileError says what is wrong in chasen.yml, in the words of the file,
// with the keys it can have and the page that explains them.
func appFileError(err error) error {
	message := unknownKey.ReplaceAllString(err.Error(), "line $1: unknown key `$2`")
	message = strings.TrimPrefix(strings.ReplaceAll(message, "yaml: unmarshal errors:\n  ", ""), "yaml: ")
	return fmt.Errorf("chasen.yml: %s\n  The keys of chasen.yml: name, server, image, registry, env, secrets, secrets_command, port, health, health_timeout, volumes, memory, backup, cron, jobs, private.\n  %s%s", message, docsURL, docsAppFile)
}

// bucket shows where the backups of the server go, or sets the bucket: the
// server tests the bucket before it saves it. The secret access key does not
// go on the command line: it comes from S3_SECRET_ACCESS_KEY, or the person
// types it, and it travels in the request, like every secret.
func bucket(creds credentials, args []string) error {
	if len(args) == 0 {
		return remote(creds, nil, os.Stdout, "bucket")
	}
	// --every alone changes only how often the replica uploads: the bucket and its secret stay.
	if onlyEvery(args) {
		return remote(creds, nil, os.Stdout, append([]string{"bucket"}, args...)...)
	}
	secret := os.Getenv("S3_SECRET_ACCESS_KEY")
	if secret == "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("the secret access key is missing: set S3_SECRET_ACCESS_KEY, or run the command at a terminal")
		}
		fmt.Fprint(os.Stderr, "Secret access key: ")
		typed, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		secret = strings.TrimSpace(string(typed))
	}
	return remote(creds, strings.NewReader(secret+"\n"), os.Stdout, append([]string{"bucket"}, args...)...)
}

// onlyEvery says if the only flag of the arguments is every, in any form
// that the flag package reads: -every, --every, with = or not.
func onlyEvery(args []string) bool {
	every := false
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name != "every" {
			return false
		}
		every = true
	}
	return every
}

// remote runs one command through the API of a server. It
// sends stdin as the request body and writes the output as it arrives.
func remote(creds credentials, stdin io.Reader, out io.Writer, args ...string) error {
	if term.IsTerminal(int(os.Stdout.Fd())) {
		out = terminalWriter{out}
	}
	code, err := protocol.Client(creds).Run(context.Background(), args[0], args[1:], stdin, out)
	if errors.Is(err, protocol.ErrUnauthorized) {
		return errUnauthorized
	}
	if code != 0 {
		// The server already printed the reason.
		os.Exit(code)
	}
	return err
}

// terminalWriter shows the output of a server in a terminal. The output holds
// text that others wrote, like the log lines of an app, and a terminal acts on
// some escape sequences: it writes the clipboard, sets the title, or moves the
// cursor. A file or a pipe gets the output as the server sent it.
type terminalWriter struct{ w io.Writer }

// Write takes one line: the client writes the output line by line.
func (t terminalWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(t.w, safeForTerminal(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

var (
	escapeSequence = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)?|\x1b.?`)
	// styling is what the server writes itself: colors, and the erase of a
	// line that a progress line uses.
	styling = regexp.MustCompile(`^\x1b\[([0-9;]*m|[0-2]?K)$`)
)

// safeForTerminal keeps the text, the line breaks, the tabs, and the styling
// of an output, and removes every other escape sequence and control character.
// The sequences go first: a bell can end one.
func safeForTerminal(output string) string {
	output = escapeSequence.ReplaceAllStringFunc(output, func(sequence string) string {
		if styling.MatchString(sequence) {
			return sequence
		}
		return ""
	})
	// Each escape that is left starts the styling.
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\r', r == '\t', r == '\x1b':
			return r
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, output)
}
