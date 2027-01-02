package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"core/shared/apicontract"
	"core/shared/config"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	"core/shared/runtimeids"
	"core/shared/sessionenv"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const resourceWaitProgressInterval = 15 * time.Minute

const (
	resourceClaim   = "claim"
	resourceRelease = "release"
	resourceCancel  = "cancel"
	resourceList    = "list"
	resourceInspect = "inspect"
)

func resourceSubcommand(args []string, stdout, stderr io.Writer) int {
	return dispatchCommandGroup(args, stdout, stderr, commandGroup{
		path:  "resource",
		usage: commandUsage{helpFile: "resource.txt"},
		routes: map[string]commandHandler{
			resourceClaim: resourceCommand(resourceClaim, leafCommandUsage(
				"kent resource claim <id> [flags]",
				"Claim a slot for the invoking Session, or return its existing grant.",
			)),
			resourceRelease: resourceCommand(resourceRelease, leafCommandUsage("kent resource release <id> [flags]",
				"Release the invoking Session's grant. Use --grant-id for conditional cleanup within the same server lifetime.")),
			resourceCancel: resourceCommand(resourceCancel, leafCommandUsage("kent resource cancel <id> [flags]",
				"Cancel the invoking Session's pending claim.")),
			resourceList: resourceCommand(resourceList, leafCommandUsage("kent resource list [flags]",
				"List registered shared resources.")),
			resourceInspect: resourceCommand(resourceInspect, leafCommandUsage("kent resource inspect <id> [flags]",
				"Show the slots, lease ages, and waiting order with blockers for a shared resource.")),
		},
	})
}

type resourceCommandOptions struct {
	action string
	name   string
	max    *uint64
	wait   *durationpb.Duration
	force  bool
	grant  *uint64
}

func resourceCommand(action string, usage commandUsage) commandHandler {
	return func(args []string, stdout, stderr io.Writer) int {
		fs := newCommandFlagSet(config.Command+" resource "+action, stderr, usage)
		jsonOut := fs.Bool("json", false, "print machine-readable JSON")
		options := resourceCommandOptions{action: action}
		switch action {
		case resourceClaim:
			registerResourcePositiveFlag(fs, "max", "`N` sets the capacity on first registration (default 1)", &options.max)
			fs.Func("wait", "`DURATION` is the maximum time to wait for a slot, e.g. 90m", func(raw string) error {
				value, err := time.ParseDuration(raw)
				if err != nil || value <= 0 {
					return fmt.Errorf("wait must be a positive duration, e.g. 90m")
				}
				options.wait = durationpb.New(value)
				return nil
			})
			fs.BoolVar(&options.force, "force", false, "allow immediate overflow or override a possible deadlock while preserving wait order")
		case resourceRelease:
			registerResourcePositiveFlag(fs, "grant-id", "`N` releases the grant only if its ID matches", &options.grant)
		}

		positionals, ok, code := parseInterspersedPositionals(fs, args)
		if !ok {
			return code
		}
		if action != resourceList {
			if len(positionals) != 1 || positionals[0] == "" {
				fmt.Fprintf(stderr, "resource %s requires one nonempty resource ID\n", action)
				return 2
			}
			options.name = positionals[0]
		} else if len(positionals) > 0 {
			fmt.Fprintln(stderr, "resource list does not accept positional arguments")
			return 2
		}
		return runResourceCommand(options, resourceCommandOutput{stdout: stdout, stderr: stderr, json: *jsonOut})
	}
}

func registerResourcePositiveFlag(fs *flag.FlagSet, name, usage string, target **uint64) {
	fs.Func(name, usage, func(raw string) error {
		value, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || value == 0 {
			return fmt.Errorf("%s must be a positive integer", name)
		}
		*target = &value
		return nil
	})
}

func runResourceCommand(options resourceCommandOptions, out resourceCommandOutput) int {
	var caller *runtimeids.SessionID
	switch options.action {
	case resourceClaim, resourceRelease, resourceCancel:
		value, ok := sessionenv.LookupSessionID(os.LookupEnv)
		if !ok {
			return out.failure(1, "session_required",
				fmt.Errorf("%s is required; run this command inside a Kent Session shell", sessionenv.SessionIDEnv))
		}
		id, err := runtimeids.ParseSessionID(value)
		if err != nil {
			return out.failure(1, "invalid_session", err)
		}
		caller = &id
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := nearestCommandConfigRoot()
	if err != nil {
		return out.failure(1, "connection_failed", err)
	}
	_, remote, err := openBindingCommandRemote(ctx, root)
	if err != nil {
		return out.requestFailure(ctx, options.name, err)
	}
	defer func() {
		if err := remote.Close(); err != nil {
			fmt.Fprintf(out.stderr, "close resource connection: %v\n", err)
		}
	}()
	if options.wait == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, bindingCommandRPCTimeout)
		defer cancel()
	}
	switch options.action {
	case resourceClaim:
		response, err := claimResourceWithProgress(ctx, remote, &resourcepb.ClaimRequest{
			CallerSessionId: caller.String(),
			Name:            options.name,
			Max:             options.max,
			Wait:            options.wait,
			Force:           options.force,
		}, out.stderr)
		if err == nil {
			return out.claim(response)
		}
		return out.requestFailure(ctx, options.name, err)
	case resourceRelease:
		response, err := remote.ReleaseResource(ctx, &resourcepb.ReleaseRequest{
			CallerSessionId: caller.String(), Name: options.name, GrantId: options.grant,
		})
		if err == nil {
			return out.change("released", response.Released, options.name, "Released", "No matching lease for")
		}
		return out.requestFailure(ctx, options.name, err)
	case resourceCancel:
		response, err := remote.CancelResourceClaim(ctx, &resourcepb.CancelRequest{
			CallerSessionId: caller.String(), Name: options.name,
		})
		if err == nil {
			return out.change("canceled", response.Canceled, options.name, "Canceled claim for", "No pending claim for")
		}
		return out.requestFailure(ctx, options.name, err)
	case resourceList:
		response, err := remote.ListResources(ctx, &emptypb.Empty{})
		if err == nil {
			return out.list(response.Resources)
		}
		return out.requestFailure(ctx, options.name, err)
	case resourceInspect:
		response, err := remote.InspectResource(ctx, &resourcepb.InspectRequest{Name: options.name})
		if err == nil {
			return out.inspect(response.Pool)
		}
		return out.requestFailure(ctx, options.name, err)
	default:
		panic("unhandled resource command")
	}
}

func claimResourceWithProgress(
	ctx context.Context, remote apicontract.ResourceService, request *resourcepb.ClaimRequest, stderr io.Writer,
) (*resourcepb.ClaimSuccess, error) {
	if request.Wait == nil {
		return remote.ClaimResource(ctx, request)
	}
	if request.Force {
		fmt.Fprintf(stderr, "Warning: --force allows waiting for %q even if this creates a possible deadlock.\n", request.Name)
	}
	type result struct {
		response *resourcepb.ClaimSuccess
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := remote.ClaimResource(ctx, request)
		done <- result{response: response, err: err}
	}()
	progress := time.NewTicker(resourceWaitProgressInterval)
	defer progress.Stop()
	for {
		select {
		case result := <-done:
			return result.response, result.err
		case <-progress.C:
			fmt.Fprintf(stderr, "Still waiting for a slot on %q\n", request.Name)
		}
	}
}
