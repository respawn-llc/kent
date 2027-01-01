package idfixture

import (
	"crypto/sha256"

	"core/shared/runtimeids"

	"github.com/google/uuid"
)

func UUID(label string) string {
	sum := sha256.Sum256([]byte(label))
	id := uuid.UUID(sum[:16])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

func TaskID(label string) runtimeids.TaskID {
	return ParseTaskID(UUID(label))
}

func ParseTaskID(raw string) runtimeids.TaskID {
	id, err := runtimeids.ParseTaskID(raw)
	if err != nil {
		panic(err)
	}
	return id
}
