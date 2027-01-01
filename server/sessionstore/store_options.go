package session

import (
	"context"
	"time"
)

type StoreOption func(*storeOptions)

type storeOptions struct {
	observer           PersistenceObserver
	reconciler         EventLogReconciliationObserver
	resolver           PersistedSessionResolver
	resolveAppendState func(context.Context, string) (AppendState, error)
	contextFactWriter  SessionContextFactWriter
	records            RecordStorage
	now                func() time.Time
	webpRecovery       WebPRecovery
}

func WithWebPRecovery(recoverOriginal WebPRecovery) StoreOption {
	return func(options *storeOptions) { options.webpRecovery = recoverOriginal }
}

func WithPersistenceObserver(observer PersistenceObserver) StoreOption {
	return func(options *storeOptions) {
		options.observer = observer
		if reconciler, ok := observer.(EventLogReconciliationObserver); ok {
			options.reconciler = reconciler
		}
	}
}

func WithPersistedSessionResolver(resolver PersistedSessionResolver) StoreOption {
	return func(options *storeOptions) {
		options.resolver = resolver
	}
}

// WithAppendStateResolver supplies the authoritative directory and revision read under the append lock.
func WithAppendStateResolver(resolve func(context.Context, string) (AppendState, error)) StoreOption {
	return func(options *storeOptions) {
		options.resolveAppendState = resolve
	}
}

func WithSessionContextFactWriter(writer SessionContextFactWriter) StoreOption {
	return func(options *storeOptions) {
		options.contextFactWriter = writer
	}
}

func WithClock(now func() time.Time) StoreOption {
	return func(options *storeOptions) {
		options.now = now
	}
}

func WithRecordStorage(records RecordStorage) StoreOption {
	return func(options *storeOptions) {
		options.records = records
	}
}

func normalizeStoreOptions(options ...StoreOption) storeOptions {
	result := storeOptions{records: fileRecordStorage{}}
	for _, option := range options {
		if option == nil {
			continue
		}
		option(&result)
	}
	if result.now == nil {
		result.now = func() time.Time {
			return time.Now().UTC()
		}
	}
	return result
}
