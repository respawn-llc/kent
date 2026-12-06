// Command codegen projects Kent's generated API contract into the mobile build.
package main

import (
	"fmt"
	"os"

	"core/shared/protoapi"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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
			details := op.Descriptor.Output().Fields().ByName("error").Message().Fields()
			for i := 0; i < details.Len(); i++ {
				field := details.Get(i)
				opt, ok := proto.GetExtension(field.Options(), sharedpb.E_KentResultField).(*sharedpb.KentResultFieldOptions)
				if !ok || opt.GetRole() != sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_ERROR_DETAIL {
					continue
				}
				if !protoreflect.Name(field.Name()).IsValid() {
					return fmt.Errorf("invalid error detail name: %s", field.Name())
				}
				if _, err := fmt.Printf("    const val %s = %q\n", field.Name(), opt.GetErrorCode()); err != nil {
					return err
				}
			}
			_, err = fmt.Println("}")
			return err
		}
	}
	return fmt.Errorf("missing ConnectionService.Handshake in generated API contract")
}
