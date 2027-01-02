package app

import "slices"

const startupPickerResidentPageLimit = 2

type startupPickerPageDirection uint8

const (
	startupPickerPageInitial startupPickerPageDirection = iota + 1
	startupPickerPageNext
	startupPickerPagePrevious
)

type startupPickerPageRequest[I any] struct {
	direction startupPickerPageDirection
	intent    I
}

func appendBoundedPickerPage[T any](pages []T, page T) []T {
	pages = append(pages, page)
	if len(pages) > startupPickerResidentPageLimit {
		pages = slices.Delete(pages, 0, len(pages)-startupPickerResidentPageLimit)
	}
	return pages
}

func prependBoundedPickerPage[T any](pages []T, page T) []T {
	pages = append([]T{page}, pages...)
	if len(pages) > startupPickerResidentPageLimit {
		pages = slices.Delete(pages, startupPickerResidentPageLimit, len(pages))
	}
	return pages
}

func flattenBoundedPickerPages[P, T any](pages []P, items func(P) []T) []T {
	count := 0
	for _, page := range pages {
		count += len(items(page))
	}
	result := make([]T, 0, count)
	for _, page := range pages {
		result = append(result, items(page)...)
	}
	return result
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
