package fiber

import (
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3/binder"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

type allBindSource func(any) (binder.Fields, string, error)

func sourceWithTag(tag string, bind func(any) (binder.Fields, error)) allBindSource {
	return func(out any) (binder.Fields, string, error) {
		fields, err := bind(out)
		return fields, tag, err
	}
}

// mergeBoundSource merges what one source provided into dst. A source that
// cannot report its paths falls back to the old non-zero merge.
func mergeBoundSource(dst, src reflect.Value, fields binder.Fields, tag string, claimed map[string]struct{}) {
	if !fields.Known {
		mergeUnsetFields(dst, src, claimed)
		return
	}

	root := &presenceNode{}
	for _, path := range fields.Paths {
		root.add(path)
	}
	mergePresentValue(dst, src, root, root.terminal, tag, claimed, nil)
	mergeUnclaimedNonZero(dst, src, claimed, nil)
}

type presenceNode struct {
	children map[string]*presenceNode
	terminal bool
}

func (n *presenceNode) add(path string) {
	current := n
	for segment := range strings.SplitSeq(path, ".") {
		if segment == "" {
			continue
		}
		segment = utilsstrings.ToLower(segment)
		if current.children == nil {
			current.children = make(map[string]*presenceNode, 1)
		}
		child := current.children[segment]
		if child == nil {
			child = &presenceNode{}
			current.children[segment] = child
		}
		current = child
	}
	current.terminal = true
}

// claimNonZeroFields protects the values dst already held before All ran, as
// the old top-level IsZero merge did.
func claimNonZeroFields(dst reflect.Value, claimed map[string]struct{}) {
	for i := range dst.NumField() {
		if !dst.Field(i).IsZero() {
			claimed[pathKey([]int{i})] = struct{}{}
		}
	}
}

// mergeUnsetFields keeps the old behavior for a binder that cannot say which
// paths it read: only non-zero values fill a field that is still zero.
func mergeUnsetFields(dst, src reflect.Value, claimed map[string]struct{}) {
	for i := range dst.NumField() {
		path := []int{i}
		dstField, srcField := dst.Field(i), src.Field(i)
		if !dstField.CanSet() || !srcField.IsValid() || claimedPath(claimed, path) {
			continue
		}
		if dstField.IsZero() && !srcField.IsZero() {
			dstField.Set(srcField)
			claimed[pathKey(path)] = struct{}{}
		}
	}
}

// mergeUnclaimedNonZero carries over values the decoder produced without a
// source key, such as a field's default. Presence-merged values are already
// claimed, so this never changes the winner among sources.
func mergeUnclaimedNonZero(dst, src reflect.Value, claimed map[string]struct{}, path []int) {
	if !dst.IsValid() || !src.IsValid() || !dst.CanSet() || claimedPath(claimed, path) {
		return
	}

	key := pathKey(path)
	typ := dst.Type()
	switch typ.Kind() {
	case reflect.Pointer:
		if src.IsNil() {
			return
		}
		if !hasClaimedDescendant(claimed, key) {
			dst.Set(src)
			claimed[key] = struct{}{}
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.New(typ.Elem()))
		}
		mergeUnclaimedNonZero(dst.Elem(), src.Elem(), claimed, path)
	case reflect.Struct:
		if isAtomicBindType(typ) {
			if !src.IsZero() {
				dst.Set(src)
				claimed[key] = struct{}{}
			}
			return
		}
		for i := range typ.NumField() {
			if dst.Field(i).CanSet() {
				mergeUnclaimedNonZero(dst.Field(i), src.Field(i), claimed, append(path, i))
			}
		}
	case reflect.Slice:
		if src.IsNil() || src.Len() == 0 {
			return
		}
		if !hasClaimedDescendant(claimed, key) {
			dst.Set(src)
			claimed[key] = struct{}{}
			return
		}
		mergeUnclaimedIndexed(dst, src, claimed, path)
	case reflect.Array:
		if src.IsZero() {
			return
		}
		if !hasClaimedDescendant(claimed, key) {
			dst.Set(src)
			claimed[key] = struct{}{}
			return
		}
		mergeUnclaimedIndexed(dst, src, claimed, path)
	case reflect.Map:
		if src.IsNil() || src.Len() == 0 {
			return
		}
		dst.Set(src)
		claimed[key] = struct{}{}
	default:
		if !src.IsZero() {
			dst.Set(src)
			claimed[key] = struct{}{}
		}
	}
}

func mergeUnclaimedIndexed(dst, src reflect.Value, claimed map[string]struct{}, path []int) {
	for i := range src.Len() {
		if dst.Kind() == reflect.Slice && i >= dst.Len() {
			growSlice(dst, i+1)
		}
		mergeUnclaimedNonZero(dst.Index(i), src.Index(i), claimed, append(path, -i-1))
	}
}

//nolint:revive // whole marks that the source provided the entire subtree, not a mode toggle
func mergePresentValue(
	dst, src reflect.Value, node *presenceNode, whole bool,
	tag string, claimed map[string]struct{}, path []int,
) {
	if node == nil || !dst.IsValid() || !src.IsValid() || !dst.CanSet() || claimedPath(claimed, path) {
		return
	}

	key := pathKey(path)
	typ := dst.Type()
	switch typ.Kind() {
	case reflect.Pointer:
		if whole {
			if !hasClaimedDescendant(claimed, key) {
				dst.Set(src)
				claimed[key] = struct{}{}
				return
			}
		}
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.New(typ.Elem()))
		}
		mergePresentValue(dst.Elem(), src.Elem(), node, whole, tag, claimed, path)
	case reflect.Struct:
		if isAtomicBindType(typ) {
			if whole {
				dst.Set(src)
				claimed[key] = struct{}{}
			}
			return
		}
		if whole {
			if !hasClaimedDescendant(claimed, key) {
				dst.Set(src)
				claimed[key] = struct{}{}
				return
			}
		}
		mergeStructFields(dst, src, node, whole, tag, claimed, path)
	case reflect.Slice, reflect.Array:
		if whole {
			if !hasClaimedDescendant(claimed, key) {
				dst.Set(src)
				claimed[key] = struct{}{}
				return
			}
		}
		mergeIndexedFields(dst, src, node, whole, tag, claimed, path)
	case reflect.Map:
		if whole || len(node.children) > 0 {
			dst.Set(src)
			claimed[key] = struct{}{}
		}
	default:
		if whole {
			dst.Set(src)
			claimed[key] = struct{}{}
		}
	}
}

//nolint:revive // whole marks that the source provided the entire subtree, not a mode toggle
func mergeStructFields(
	dst, src reflect.Value, node *presenceNode, whole bool,
	tag string, claimed map[string]struct{}, path []int,
) {
	typ := dst.Type()
	for i := range typ.NumField() {
		dstField, srcField := dst.Field(i), src.Field(i)
		if !dstField.CanSet() {
			continue
		}

		field := typ.Field(i)
		name, ignored := bindFieldName(&field, tag)
		if ignored {
			continue
		}

		var child *presenceNode
		childWhole := whole
		if !whole {
			child = node.children[name]
			if child == nil && !field.Anonymous {
				continue
			}
			if child != nil {
				childWhole = child.terminal
			}
		}

		if child != nil || whole {
			mergePresentValue(dstField, srcField, child, childWhole, tag, claimed, append(path, i))
		}

		// An anonymous embedded struct also contributes its fields by their
		// promoted names, which are children of the current node, not this
		// struct field's own name.
		if !whole && field.Anonymous && isStructField(field.Type) {
			mergePresentValue(dstField, srcField, node, false, tag, claimed, append(path, i))
		}
	}
}

//nolint:revive // whole marks that the source provided the entire subtree, not a mode toggle
func mergeIndexedFields(
	dst, src reflect.Value, node *presenceNode, whole bool,
	tag string, claimed map[string]struct{}, path []int,
) {
	length := src.Len()
	if dst.Kind() == reflect.Array {
		length = min(dst.Len(), src.Len())
	}

	for i := range length {
		var child *presenceNode
		childWhole := whole
		if !whole {
			child = node.children[strconv.Itoa(i)]
			if child == nil {
				continue
			}
			childWhole = child.terminal
		}
		if dst.Kind() == reflect.Slice && i >= dst.Len() {
			growSlice(dst, i+1)
		}
		mergePresentValue(dst.Index(i), src.Index(i), child, childWhole, tag, claimed, append(path, -i-1))
	}
}

func growSlice(dst reflect.Value, length int) {
	if length <= dst.Cap() {
		dst.SetLen(length)
		return
	}
	grown := reflect.MakeSlice(dst.Type(), length, length)
	reflect.Copy(grown, dst)
	dst.Set(grown)
}

func isStructField(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Struct
}

var bindTimeType = reflect.TypeFor[time.Time]()

func isAtomicBindType(t reflect.Type) bool {
	if t == bindTimeType {
		return true
	}
	if t.Kind() != reflect.Struct {
		return true
	}
	for i := range t.NumField() {
		if t.Field(i).IsExported() {
			return false
		}
	}
	return true
}

func bindFieldName(field *reflect.StructField, tag string) (string, bool) {
	name := field.Tag.Get(tag)
	if first, _, found := strings.Cut(name, ","); found {
		name = first
	}
	if name == "-" {
		return "", true
	}
	if name == "" {
		name = field.Name
	}
	return utilsstrings.ToLower(name), false
}

func claimedPath(claimed map[string]struct{}, path []int) bool {
	for end := 1; end <= len(path); end++ {
		if _, ok := claimed[pathKey(path[:end])]; ok {
			return true
		}
	}
	return false
}

func hasClaimedDescendant(claimed map[string]struct{}, key string) bool {
	prefix := key + "/"
	for claimedKey := range claimed {
		if strings.HasPrefix(claimedKey, prefix) {
			return true
		}
	}
	return false
}

func pathKey(path []int) string {
	key := make([]byte, 0, len(path)*4)
	for i, part := range path {
		if i > 0 {
			key = append(key, '/')
		}
		if part >= 0 {
			key = append(key, 'f')
			key = strconv.AppendInt(key, int64(part), 10)
			continue
		}
		key = append(key, 'i')
		key = strconv.AppendInt(key, int64(-part-1), 10)
	}
	return string(key)
}
