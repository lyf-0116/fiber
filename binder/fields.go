package binder

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
)

// Fields describes the paths a binder read from its source. Known is false
// when the binder cannot observe the source, such as a custom body decoder.
type Fields struct {
	Paths []string
	Known bool
}

func knownFields(paths []string) Fields {
	return Fields{Paths: slices.Clone(paths), Known: true}
}

// decodedFields extracts the paths present in a body decoded to a generic value.
func decodedFields(decode func([]byte, any) error, body []byte) Fields {
	var value any
	if err := decode(body, &value); err != nil {
		return Fields{}
	}

	return fieldsFromValue(value)
}

func fieldsFromValue(value any) Fields {
	var paths []string
	appendValuePaths(&paths, "", value)
	return knownFields(paths)
}

func appendValuePaths(paths *[]string, prefix string, value any) {
	v := reflect.ValueOf(value)
	if !v.IsValid() {
		if prefix != "" {
			*paths = append(*paths, prefix)
		}
		return
	}

	switch v.Kind() {
	case reflect.Map:
		if v.Len() == 0 {
			if prefix != "" {
				*paths = append(*paths, prefix)
			}
			return
		}
		iter := v.MapRange()
		for iter.Next() {
			path := joinFieldPath(prefix, mapFieldKey(iter.Key()))
			appendValuePaths(paths, path, iter.Value().Interface())
		}
	case reflect.Slice, reflect.Array:
		if v.Len() == 0 {
			if prefix != "" {
				*paths = append(*paths, prefix)
			}
			return
		}
		for i := range v.Len() {
			appendValuePaths(paths, joinFieldPath(prefix, strconv.Itoa(i)), v.Index(i).Interface())
		}
	default:
		if prefix != "" {
			*paths = append(*paths, prefix)
		}
	}
}

func mapFieldKey(key reflect.Value) string {
	if key.Kind() == reflect.String {
		return key.String()
	}
	return fmt.Sprint(key.Interface())
}

func joinFieldPath(prefix, segment string) string {
	if prefix == "" {
		return segment
	}
	return prefix + "." + segment
}

// xmlFields extracts the element paths of an XML body, leaving out the root
// element, which names the destination type rather than one of its fields.
func xmlFields(body []byte) (Fields, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var (
		paths []string
		stack []xmlFieldFrame
	)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return knownFields(paths), nil
		}
		if err != nil {
			return Fields{}, fmt.Errorf("parse xml fields: %w", err)
		}

		switch element := token.(type) {
		case xml.StartElement:
			if len(stack) == 0 {
				stack = append(stack, xmlFieldFrame{})
				continue
			}
			stack[len(stack)-1].hasChild = true
			parent := stack[len(stack)-1].path
			stack = append(stack, xmlFieldFrame{path: joinFieldPath(parent, element.Name.Local)})
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if frame.path != "" && !frame.hasChild {
				paths = append(paths, frame.path)
			}
		}
	}
}

type xmlFieldFrame struct {
	path     string
	hasChild bool
}
