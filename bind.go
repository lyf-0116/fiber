package fiber

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/schema"
)

// CustomBinder An interface to register custom binders.
type CustomBinder interface {
	Name() string
	MIMETypes() []string
	Parse(c Ctx, out any) error
}

// StructValidator is an interface to register custom struct validator for binding.
type StructValidator interface {
	Validate(out any) error
}

var bindPool = sync.Pool{
	New: func() any {
		return &Bind{
			shouldSkipErrHandling: true,
		}
	},
}

// Bind provides helper methods for binding request data to Go values.
// By default (manual mode), parsing failures are returned as *BindError; use errors.As to extract source and field details.
// With WithAutoHandling(), parsing failures set HTTP 400 and return *Error instead.
type Bind struct {
	ctx                   Ctx
	shouldSkipErrHandling bool
	shouldSkipValidation  bool
}

type fieldTracking uint8

const (
	fieldsOff fieldTracking = iota
	fieldsOn
)

// BindError source constants for BindError.Source.
const (
	BindSourceURI        = "uri"
	BindSourceQuery      = "query"
	BindSourceHeader     = "header"
	BindSourceCookie     = "cookie"
	BindSourceBody       = "body"
	BindSourceRespHeader = "respHeader"
)

// BindError wraps a binding failure with the source and field that failed.
// Use errors.As(err, &be) to extract it when you need to branch on source
// (e.g. 404 for URI vs 400 for body).
type BindError struct {
	Err    error  // underlying error; use errors.As to inspect
	Source string // binding source: uri, query, body, header, cookie, or respHeader (see BindSource* constants)
	Field  string // struct field or tag key that failed (best-effort, may be empty)
}

func (e *BindError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("bind %q from %s: %v", e.Field, e.Source, e.Err)
	}
	return fmt.Sprintf("bind from %s: %v", e.Source, e.Err)
}

func (e *BindError) Unwrap() error {
	return e.Err
}

func extractFieldFromError(err error) string {
	if convErr, ok := errors.AsType[schema.ConversionError](err); ok {
		return convErr.Key
	}
	if unknownKey, ok := errors.AsType[schema.UnknownKeyError](err); ok {
		return unknownKey.Key
	}
	if emptyField, ok := errors.AsType[schema.EmptyFieldError](err); ok {
		return emptyField.Key
	}
	if multiErr, ok := errors.AsType[schema.MultiError](err); ok {
		for k := range multiErr {
			return k
		}
	}
	if unmarshalErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return unmarshalErr.Field
	}
	return ""
}

func newBindError(source string, raw error) *BindError {
	return &BindError{Source: source, Field: extractFieldFromError(raw), Err: raw}
}

// AcquireBind returns Bind reference from bind pool.
func AcquireBind() *Bind {
	b, ok := bindPool.Get().(*Bind)
	if !ok {
		panic(errBindPoolTypeAssertion)
	}

	return b
}

// ReleaseBind returns b acquired via Bind to bind pool.
func ReleaseBind(b *Bind) {
	b.release()
	bindPool.Put(b)
}

// releasePooledBinder resets a binder and returns it to its pool.
// It should be used with defer to ensure proper cleanup of pooled binders.
func releasePooledBinder[T interface{ Reset() }](pool *sync.Pool, bind T) {
	bind.Reset()
	binder.PutToThePool(pool, bind)
}

func (b *Bind) release() {
	b.ctx = nil
	b.shouldSkipErrHandling = true
	b.shouldSkipValidation = false
}

// WithoutAutoHandling If you want to handle binder errors manually, you can use `WithoutAutoHandling`.
// It's default behavior of binder.
func (b *Bind) WithoutAutoHandling() *Bind {
	b.shouldSkipErrHandling = true

	return b
}

// WithAutoHandling If you want to handle binder errors automatically, you can use `WithAutoHandling`.
// If there's an error, it will return the error and set HTTP status to `400 Bad Request`.
// You must still return on error explicitly
func (b *Bind) WithAutoHandling() *Bind {
	b.shouldSkipErrHandling = false

	return b
}

// SkipValidation enables or disables struct validation. The setting stays on the
// Bind that c.Bind() returns, so it applies to every later bind of the request
// until SkipValidation is called again, and ends with the request.
func (b *Bind) SkipValidation(skip bool) *Bind {
	b.shouldSkipValidation = skip

	return b
}

// Check WithAutoHandling/WithoutAutoHandling errors and return it by usage.
func (b *Bind) returnErr(err error) error {
	if nilerror.IsNil(err) {
		return nil
	}

	var fiberErr *Error
	matched := errors.As(err, &fiberErr)
	if matched && fiberErr == nil {
		return nil
	}

	if b.shouldSkipErrHandling {
		return err
	}

	b.ctx.Status(StatusBadRequest)
	return NewError(StatusBadRequest, "Bad request: "+err.Error())
}

// returnBindErr runs returnErr and, if the result is not a *Error, wraps it in *BindError.
// Use for binding parse failures; use returnErr directly for Custom and validation errors.
func (b *Bind) returnBindErr(err error, source string) error {
	if retErr := b.returnErr(err); retErr != nil {
		var fiberErr *Error
		if errors.As(retErr, &fiberErr) && fiberErr != nil {
			return fiberErr
		}
		return newBindError(source, retErr)
	}
	return nil
}

// Struct validation.
func (b *Bind) validateStruct(out any) error {
	if b.shouldSkipValidation {
		return nil
	}

	validator := b.ctx.App().config.StructValidator
	if validator == nil {
		return nil
	}

	t := reflect.TypeOf(out)
	if t == nil {
		return nil
	}

	// Unwrap pointers (e.g. *T, **T) to inspect the underlying destination type.
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return nil
	}

	return validator.Validate(out)
}

// Custom To use custom binders, you have to use this method.
// You can register them from RegisterCustomBinder method of Fiber instance.
// They're checked by name, if it's not found, it will return an error.
// NOTE: WithAutoHandling/WithAutoHandling is still valid for Custom binders.
func (b *Bind) Custom(name string, dest any) error {
	binders := b.ctx.App().customBinders
	for _, customBinder := range binders {
		if customBinder.Name() == name {
			if err := b.returnBindErr(customBinder.Parse(b.ctx, dest), name); err != nil {
				return err
			}
			return b.validateStruct(dest)
		}
	}

	return ErrCustomBinderNotFound
}

// Header binds the request header strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) Header(out any) error {
	_, err := b.bindHeader(out, fieldsOff)
	return err
}

func (b *Bind) headerWithFields(out any) (binder.Fields, error) {
	return b.bindHeader(out, fieldsOn)
}

func (b *Bind) bindHeader(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.HeaderBinding](&binder.HeaderBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.HeaderBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Request(), out)
	} else {
		err = bind.Bind(b.ctx.Request(), out)
	}
	err = b.returnBindErr(err, BindSourceHeader)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// RespHeader binds the response header strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) RespHeader(out any) error {
	bind := binder.GetFromThePool[*binder.RespHeaderBinding](&binder.RespHeaderBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.RespHeaderBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(b.ctx.Response(), out), BindSourceRespHeader); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// Cookie binds the request cookie strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// NOTE: If your cookie is like key=val1,val2; they'll be bound as a slice if your map is map[string][]string. Else, it'll use last element of cookie.
func (b *Bind) Cookie(out any) error {
	_, err := b.bindCookie(out, fieldsOff)
	return err
}

func (b *Bind) cookieWithFields(out any) (binder.Fields, error) {
	return b.bindCookie(out, fieldsOn)
}

func (b *Bind) bindCookie(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.CookieBinding](&binder.CookieBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.CookieBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(&b.ctx.RequestCtx().Request, out)
	} else {
		err = bind.Bind(&b.ctx.RequestCtx().Request, out)
	}
	err = b.returnBindErr(err, BindSourceCookie)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// Query binds the query string into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) Query(out any) error {
	_, err := b.bindQuery(out, fieldsOff)
	return err
}

func (b *Bind) queryWithFields(out any) (binder.Fields, error) {
	return b.bindQuery(out, fieldsOn)
}

func (b *Bind) bindQuery(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.QueryBinding](&binder.QueryBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.QueryBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(&b.ctx.RequestCtx().Request, out)
	} else {
		err = bind.Bind(&b.ctx.RequestCtx().Request, out)
	}
	err = b.returnBindErr(err, BindSourceQuery)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// JSON binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) JSON(out any) error {
	_, err := b.bindJSON(out, fieldsOff)
	return err
}

func (b *Bind) bindJSON(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.JSONBinding](&binder.JSONBinderPool)
	bind.JSONDecoder = b.ctx.App().Config().JSONDecoder

	defer releasePooledBinder(&binder.JSONBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Body(), out)
	} else {
		err = bind.Bind(b.ctx.Body(), out)
	}
	err = b.returnBindErr(err, BindSourceBody)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// CBOR binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) CBOR(out any) error {
	_, err := b.bindCBOR(out, fieldsOff)
	return err
}

func (b *Bind) bindCBOR(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.CBORBinding](&binder.CBORBinderPool)
	bind.CBORDecoder = b.ctx.App().Config().CBORDecoder

	defer releasePooledBinder(&binder.CBORBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Body(), out)
	} else {
		err = bind.Bind(b.ctx.Body(), out)
	}
	err = b.returnBindErr(err, BindSourceBody)
	if err != nil {
		return binder.Fields{}, err
	}
	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// XML binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) XML(out any) error {
	_, err := b.bindXML(out, fieldsOff)
	return err
}

func (b *Bind) bindXML(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.XMLBinding](&binder.XMLBinderPool)
	bind.XMLDecoder = b.ctx.App().config.XMLDecoder

	defer releasePooledBinder(&binder.XMLBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Body(), out)
	} else {
		err = bind.Bind(b.ctx.Body(), out)
	}
	err = b.returnBindErr(err, BindSourceBody)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// Form binds the form into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// If Content-Type is "application/x-www-form-urlencoded" or "multipart/form-data", it will bind the form values.
// Multipart file fields are supported using *multipart.FileHeader, []*multipart.FileHeader, or *[]*multipart.FileHeader.
func (b *Bind) Form(out any) error {
	_, err := b.bindForm(out, fieldsOff)
	return err
}

func (b *Bind) bindForm(out any, track fieldTracking) (binder.Fields, error) {
	// The Content-Type is deliberately not normalized here: FormBinding.Bind opens
	// by doing it itself, so a fold here would be a second pass over the same
	// header. Body still folds, because it must read the media type to dispatch.
	bind := binder.GetFromThePool[*binder.FormBinding](&binder.FormBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers
	bind.MaxBodySize = b.ctx.App().config.BodyLimit

	defer releasePooledBinder(&binder.FormBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(&b.ctx.RequestCtx().Request, out)
	} else {
		err = bind.Bind(&b.ctx.RequestCtx().Request, out)
	}
	err = b.returnBindErr(err, BindSourceBody)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// URI binds the route parameters into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) URI(out any) error {
	_, err := b.bindURI(out, fieldsOff)
	return err
}

func (b *Bind) uriWithFields(out any) (binder.Fields, error) {
	return b.bindURI(out, fieldsOn)
}

func (b *Bind) bindURI(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.URIBinding](&binder.URIBinderPool)

	defer releasePooledBinder(&binder.URIBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Route().Params, b.ctx.Params, out)
	} else {
		err = bind.Bind(b.ctx.Route().Params, b.ctx.Params, out)
	}
	err = b.returnBindErr(err, BindSourceURI)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// MsgPack binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) MsgPack(out any) error {
	_, err := b.bindMsgPack(out, fieldsOff)
	return err
}

func (b *Bind) bindMsgPack(out any, track fieldTracking) (binder.Fields, error) {
	bind := binder.GetFromThePool[*binder.MsgPackBinding](&binder.MsgPackBinderPool)
	bind.MsgPackDecoder = b.ctx.App().Config().MsgPackDecoder

	defer releasePooledBinder(&binder.MsgPackBinderPool, bind)

	var (
		fields binder.Fields
		err    error
	)
	if track == fieldsOn {
		fields, err = bind.BindWithFields(b.ctx.Body(), out)
	} else {
		err = bind.Bind(b.ctx.Body(), out)
	}
	err = b.returnBindErr(err, BindSourceBody)
	if err != nil {
		return binder.Fields{}, err
	}

	err = b.validateStruct(out)
	if err != nil {
		return binder.Fields{}, err
	}
	return fields, nil
}

// Body binds the request body into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// It supports decoding the following content types based on the Content-Type header:
// application/json, application/vnd.msgpack, application/xml, text/xml, application/cbor,
// application/x-www-form-urlencoded, multipart/form-data
// Custom binders are checked first, so the first one whose MIMETypes() holds the
// request's content type runs instead of the built-in decoder for that type.
// If neither matches the content type, it will return an ErrUnprocessableEntity error.
func (b *Bind) Body(out any) error {
	_, _, err := b.bindBody(out, fieldsOff)
	return err
}

func (b *Bind) bodyWithFields(out any) (binder.Fields, string, error) {
	return b.bindBody(out, fieldsOn)
}

func (b *Bind) bindBody(out any, track fieldTracking) (binder.Fields, string, error) {
	ctype := bindMediaType(&b.ctx.RequestCtx().Request.Header)

	// Check custom binders
	binders := b.ctx.App().customBinders
	for _, customBinder := range binders {
		if slices.Contains(customBinder.MIMETypes(), ctype) {
			if err := b.returnBindErr(customBinder.Parse(b.ctx, out), BindSourceBody); err != nil {
				return binder.Fields{}, "", err
			}
			if err := b.validateStruct(out); err != nil {
				return binder.Fields{}, "", err
			}
			return binder.Fields{}, "", nil
		}
	}

	// Parse body accordingly
	switch ctype {
	case MIMEApplicationJSON:
		fields, err := b.bindJSON(out, track)
		return fields, "json", err
	case MIMEApplicationMsgPack:
		fields, err := b.bindMsgPack(out, track)
		return fields, "msgpack", err
	case MIMETextXML, MIMEApplicationXML:
		fields, err := b.bindXML(out, track)
		return fields, "xml", err
	case MIMEApplicationCBOR:
		fields, err := b.bindCBOR(out, track)
		return fields, "cbor", err
	case MIMEApplicationForm, MIMEMultipartForm:
		fields, err := b.bindForm(out, track)
		return fields, "form", err
	}

	// No suitable content type found
	return binder.Fields{}, "", ErrUnprocessableEntity
}

type bindSource int

const (
	sourceURI bindSource = iota
	sourceBody
	sourceQuery
	sourceHeader
	sourceCookie
)

type cachedPrecedence struct {
	err     error
	sources []bindSource
}

var bindingPrecedenceCache sync.Map // map[reflect.Type]cachedPrecedence

func getBindingPrecedence(t reflect.Type) ([]bindSource, error) {
	if cached, ok := bindingPrecedenceCache.Load(t); ok {
		if cp, ok := cached.(cachedPrecedence); ok {
			return cp.sources, cp.err
		}
	}
	var precedence []bindSource
	var tagFound bool
	for i := range t.NumField() {
		if tag := t.Field(i).Tag.Get("binding_source"); tag != "" {
			if tagFound {
				err := fmt.Errorf("multiple binding_source tags found on struct %s", t.Name())
				bindingPrecedenceCache.Store(t, cachedPrecedence{err: err, sources: nil})
				return nil, err
			}
			tagFound = true

			parts := strings.SplitSeq(tag, ",")
			for p := range parts {
				sourceName := strings.TrimSpace(p)
				if sourceName == "" {
					continue
				}
				var source bindSource
				switch sourceName {
				case "uri":
					source = sourceURI
				case "body":
					source = sourceBody
				case "query":
					source = sourceQuery
				case "header":
					source = sourceHeader
				case "cookie":
					source = sourceCookie
				default:
					err := fmt.Errorf("unknown binding_source %q", sourceName)
					bindingPrecedenceCache.Store(t, cachedPrecedence{err: err, sources: nil})
					return nil, err
				}

				// check for duplicates
				if !slices.Contains(precedence, source) {
					precedence = append(precedence, source)
				}
			}
		}
	}
	bindingPrecedenceCache.Store(t, cachedPrecedence{err: nil, sources: precedence})
	return precedence, nil
}

// hasBodySource reports whether All binds the body: both Content-Type and body are set.
// Content-Type goes first, so a streamed body All does not bind stays unread.
func (b *Bind) hasBodySource() (bool, error) {
	req := b.ctx.Request()
	if len(req.Header.ContentType()) == 0 {
		return false, nil
	}
	if err := bodystream.Buffer(req, b.ctx.App().config.BodyLimit); err != nil {
		return false, b.returnBindErr(err, BindSourceBody)
	}
	return len(req.Body()) > 0, nil
}

// All binds values from URI params, the request body, the query string,
// headers, and cookies into the provided struct in precedence order.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) All(out any) error {
	outVal := reflect.ValueOf(out)
	if outVal.Kind() != reflect.Pointer || outVal.Elem().Kind() != reflect.Struct {
		return ErrUnprocessableEntity
	}

	outElem := outVal.Elem()

	sources := make([]allBindSource, 0, 5)
	customPrecedence, err := getBindingPrecedence(outElem.Type())
	if err != nil {
		// Note: A malformed binding_source tag is a programmer error, not a client error.
		// Returning the raw error here bypasses b.returnErr, intentionally resulting in a 500
		// rather than a 400 even in auto-handling mode.
		return err
	}

	if len(customPrecedence) > 0 {
		for _, source := range customPrecedence {
			switch source {
			case sourceURI:
				sources = append(sources, sourceWithTag("uri", b.uriWithFields))
			case sourceBody:
				hasBody, err := b.hasBodySource()
				if err != nil {
					return err
				}
				if hasBody {
					sources = append(sources, b.bodyWithFields)
				}
			case sourceQuery:
				sources = append(sources, sourceWithTag("query", b.queryWithFields))
			case sourceHeader:
				sources = append(sources, sourceWithTag("header", b.headerWithFields))
			case sourceCookie:
				sources = append(sources, sourceWithTag("cookie", b.cookieWithFields))
			}
		}
	} else {
		// Precedence: URL Params -> Body -> Query -> Headers -> Cookies
		sources = append(sources, sourceWithTag("uri", b.uriWithFields))

		hasBody, err := b.hasBodySource()
		if err != nil {
			return err
		}
		if hasBody {
			sources = append(sources, b.bodyWithFields)
		}
		sources = append(sources,
			sourceWithTag("query", b.queryWithFields),
			sourceWithTag("header", b.headerWithFields),
			sourceWithTag("cookie", b.cookieWithFields),
		)
	}

	prevSkip := b.shouldSkipValidation
	b.shouldSkipValidation = true

	scratch := reflect.New(outElem.Type()).Elem()
	scratch.Set(outElem)
	claimed := make(map[string]struct{})
	claimNonZeroFields(scratch, claimed)

	for _, source := range sources {
		tempStruct := reflect.New(outElem.Type())
		fields, tag, err := source(tempStruct.Interface())
		if err != nil {
			b.shouldSkipValidation = prevSkip
			return err
		}

		mergeBoundSource(scratch, tempStruct.Elem(), fields, tag, claimed)
	}

	b.shouldSkipValidation = prevSkip
	if err := b.returnErr(b.validateStruct(scratch.Addr().Interface())); err != nil {
		return err
	}

	outElem.Set(scratch)
	return nil
}
