// Command codegen projects Kent's generated API contract into the mobile build.
package main

import (
	"fmt"
	"maps"
	"os"
	"slices"

	"core/shared/protoapi"
	"core/shared/protocol"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	operations, err := protoapi.Operations()
	if err != nil {
		return err
	}
	for _, op := range operations {
		if op.Descriptor.FullName() == "kent.api.connection.ConnectionService.Handshake" {
			_, err = fmt.Printf(`package sh.kent.mobile.network.generated

internal object HandshakeOperation {
    const val name = %q
    const val path = %q
    const val version = %q
    val request = %s.ADAPTER
    val result = %s.ADAPTER
`, op.Name, protocol.RPCPath, protocol.Version, op.Descriptor.Input().FullName(), op.Descriptor.Output().FullName())
			if err != nil {
				return err
			}
			failure, code, details, err := protoapi.ResultFailureFields(op.Descriptor.Output())
			if err != nil {
				return err
			}
			codes := slices.Sorted(maps.Keys(details))
			for _, value := range codes {
				if _, err := fmt.Printf("    const val %s = %q\n", details[value].Name(), value); err != nil {
					return err
				}
			}
			fmt.Printf("    fun hasDeclaredDetail(failure: %s): Boolean = when (failure.%s) {\n", failure.Message().FullName(), code.Name())
			for _, value := range codes {
				field := details[value].Name()
				fmt.Printf("        %s -> failure.%s != null\n", field, field)
			}
			fmt.Println("        else -> true\n    }")
			_, err = fmt.Println("}")
			return err
		}
	}
	return fmt.Errorf("missing ConnectionService.Handshake in generated API contract")
}
