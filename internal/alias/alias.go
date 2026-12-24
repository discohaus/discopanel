package alias

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	models "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// System metadata exposed to alias templates
type Host struct {
	UID      int    `json:"uid"`
	GID      int    `json:"gid"`
	Hostname string `json:"hostname"`
}

// Callback returning current panel hostname
var hostnameSource func() string

// Sets callback used to resolve host.hostname
func SetHostnameSource(fn func() string) {
	hostnameSource = fn
}

// Returns primary server or panel hostname
func resolveHostname(ctx *Context) string {
	if ctx.Server != nil && len(ctx.Server.ProxyHostnames) > 0 {
		return ctx.Server.ProxyHostnames[0]
	}
	if hostnameSource != nil {
		return hostnameSource()
	}
	return ""
}

// Data objects exposed during alias substitution
type Context struct {
	Server           *v1.Server
	ServerProperties *v1.ServerProperties
	Module           *v1.Module
	Modules          map[string]*v1.Module // Sibling modules keyed by name
	Host             *Host
	Config           *config.Config
}

// Creates alias context with host UID and GID
func NewContext() *Context {
	return &Context{
		Host: &Host{
			UID: os.Getuid(),
			GID: os.Getgid(),
		},
	}
}

// Populates derived ports, paths, and hostname fields
func (ctx *Context) populateComputed() {
	if ctx.Server != nil {
		ctx.Server.ContainerPort = int32(models.InContainerPort(ctx.Server))
	}
	if ctx.Config != nil {
		if ctx.Module != nil && ctx.Module.DataPath == "" {
			ctx.Module.DataPath = models.ModuleDataDir(ctx.Config.Storage.DataDir, ctx.Module.Id)
		}
		for _, sibling := range ctx.Modules {
			if sibling != nil && sibling.DataPath == "" {
				sibling.DataPath = models.ModuleDataDir(ctx.Config.Storage.DataDir, sibling.Id)
			}
		}
	}
	if ctx.Host == nil {
		ctx.Host = &Host{UID: os.Getuid(), GID: os.Getgid()}
	}
	if ctx.Host.Hostname == "" {
		ctx.Host.Hostname = resolveHostname(ctx)
	}
}

// Lists all available aliases with current example values
func GetAvailableAliases(ctx *Context) []*v1.AliasInfo {
	if ctx == nil {
		ctx = NewContext()
	}
	ctx.populateComputed()

	// Scan zero values first to include all static aliases
	staticSources := []struct {
		prefix   string
		category v1.AliasCategory
		zeroVal  reflect.Value
	}{
		{"host", v1.AliasCategory_ALIAS_CATEGORY_SPECIAL, reflect.ValueOf(Host{})},
		{"config", v1.AliasCategory_ALIAS_CATEGORY_SPECIAL, reflect.ValueOf(config.Config{})},
		{"server", v1.AliasCategory_ALIAS_CATEGORY_SERVER, reflect.ValueOf(v1.Server{})},
		{"server.config", v1.AliasCategory_ALIAS_CATEGORY_SERVER, reflect.ValueOf(v1.ServerProperties{})},
		{"module", v1.AliasCategory_ALIAS_CATEGORY_MODULE, reflect.ValueOf(v1.Module{})},
	}

	// Scan live context values for examples and dynamic aliases
	contextSources := []struct {
		prefix   string
		category v1.AliasCategory
		value    any
	}{
		{"host", v1.AliasCategory_ALIAS_CATEGORY_SPECIAL, ctx.Host},
		{"config", v1.AliasCategory_ALIAS_CATEGORY_SPECIAL, ctx.Config},
		{"server", v1.AliasCategory_ALIAS_CATEGORY_SERVER, ctx.Server},
		{"server.config", v1.AliasCategory_ALIAS_CATEGORY_SERVER, ctx.ServerProperties},
		{"module", v1.AliasCategory_ALIAS_CATEGORY_MODULE, ctx.Module},
	}

	aliasMap := make(map[string]*v1.AliasInfo)

	for _, src := range staticSources {
		for _, a := range generateAliasesFromValue(src.zeroVal, src.prefix, src.category) {
			aliasMap[a.Alias] = a
		}
	}

	for _, src := range contextSources {
		if v := reflect.ValueOf(src.value); v.IsValid() && !v.IsNil() {
			for _, a := range generateAliasesFromValue(v.Elem(), src.prefix, src.category) {
				if existing, ok := aliasMap[a.Alias]; ok {
					existing.ExampleValue = a.ExampleValue
				} else {
					aliasMap[a.Alias] = a
				}
			}
		}
	}

	aliases := make([]*v1.AliasInfo, 0, len(aliasMap))
	for _, info := range aliasMap {
		aliases = append(aliases, info)
	}

	// Sort by category then name for stable output
	sort.Slice(aliases, func(i, j int) bool {
		if aliases[i].Category != aliases[j].Category {
			return aliases[i].Category < aliases[j].Category
		}
		return aliases[i].Alias < aliases[j].Alias
	})

	return aliases
}

// Returns map of alias placeholders to resolved values
func GetResolvedAliases(ctx *Context) map[string]string {
	resolved := make(map[string]string)
	for _, info := range GetAvailableAliases(ctx) {
		resolved[info.Alias] = info.ExampleValue
	}
	return resolved
}

// Recursively extracts leaf aliases from a struct or slice
func generateAliasesFromValue(val reflect.Value, prefix string, category v1.AliasCategory) []*v1.AliasInfo {
	var aliases []*v1.AliasInfo

	for val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return aliases
		}
		val = val.Elem()
	}

	switch val.Kind() {
	case reflect.Struct:
		t := val.Type()
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			if isSecretField(t, field) {
				continue
			}
			if strings.Contains(field.Tag.Get("gorm"), "-") {
				continue
			}
			jsonTag := field.Tag.Get("json")
			if jsonTag == "" || jsonTag == "-" {
				continue
			}
			jsonName := strings.Split(jsonTag, ",")[0]
			if jsonName == "" {
				continue
			}
			fieldVal := val.Field(i)
			aliases = append(aliases, generateAliasesFromValue(fieldVal, prefix+"."+jsonName, category)...)
		}
	case reflect.Slice:
		// Treat string slices as leaf values using first element
		if val.Type().Elem().Kind() == reflect.String {
			aliases = append(aliases, &v1.AliasInfo{
				Alias:        "{{" + prefix + "}}",
				Path:         prefix,
				Description:  generateDescription(prefix),
				Category:     category,
				ExampleValue: formatValue(val),
				FieldType:    val.Type().String(),
			})
			break
		}
		for i := 0; i < val.Len(); i++ {
			elem := val.Index(i)
			for elem.Kind() == reflect.Pointer {
				if elem.IsNil() {
					break
				}
				elem = elem.Elem()
			}
			if elem.Kind() == reflect.Struct {
				if name := getFieldValueByJSONName(elem, "name"); name != "" {
					aliases = append(aliases, generateAliasesFromValue(elem, prefix+"."+name, category)...)
				}
			}
		}
	default:
		aliases = append(aliases, &v1.AliasInfo{
			Alias:        "{{" + prefix + "}}",
			Path:         prefix,
			Description:  generateDescription(prefix),
			Category:     category,
			ExampleValue: formatValue(val),
			FieldType:    val.Type().String(),
		})
	}

	return aliases
}

// Reports whether a struct field is hidden as secret
func isSecretField(owner reflect.Type, field reflect.StructField) bool {
	if field.Tag.Get("alias") == "secret" {
		return true
	}
	return protoSecretNames(owner)[strings.Split(field.Tag.Get("json"), ",")[0]]
}

var protoSecretCache sync.Map

// Returns password field names defined on a protobuf message
func protoSecretNames(t reflect.Type) map[string]bool {
	if cached, ok := protoSecretCache.Load(t); ok {
		return cached.(map[string]bool)
	}
	names := map[string]bool{}
	if msg, ok := reflect.New(t).Interface().(proto.Message); ok {
		for _, p := range protometa.Props(msg.ProtoReflect().Descriptor()) {
			if p.Meta.Input == "password" {
				names[string(p.Field.Name())] = true
			}
		}
	}
	protoSecretCache.Store(t, names)
	return names
}

// Reads formatted struct field value by JSON tag name
func getFieldValueByJSONName(val reflect.Value, jsonName string) string {
	for val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return ""
		}
		val = val.Elem()
	}
	if val.Kind() != reflect.Struct {
		return ""
	}
	t := val.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if isSecretField(t, field) {
			continue
		}
		jsonTag := field.Tag.Get("json")
		if jsonTag == "" {
			continue
		}
		if strings.Split(jsonTag, ",")[0] == jsonName {
			return formatValue(val.Field(i))
		}
	}
	return ""
}

// Formats a reflected value as a string
func formatValue(v reflect.Value) string {
	if v.IsValid() && v.CanInterface() {
		if e, ok := v.Interface().(protoreflect.Enum); ok {
			return protometa.Name(e)
		}
		if named, ok := v.Interface().(interface{ Name() string }); ok {
			return named.Name()
		}
	}
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fmt.Sprintf("%d", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fmt.Sprintf("%d", v.Uint())
	case reflect.Float32, reflect.Float64:
		return fmt.Sprintf("%g", v.Float())
	case reflect.Bool:
		return fmt.Sprintf("%t", v.Bool())
	case reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		return formatValue(v.Elem())
	case reflect.Slice:
		// Use first element for string slices
		if v.Len() > 0 && v.Type().Elem().Kind() == reflect.String {
			return v.Index(0).String()
		}
		return ""
	default:
		return ""
	}
}

// Builds readable description text from an alias path
func generateDescription(path string) string {
	prefix := path
	fieldName := path
	if i := strings.LastIndex(path, "."); i >= 0 {
		prefix = path[:i]
		fieldName = path[i+1:]
	}

	// Split camelCase and acronyms into words
	var words []string
	var current strings.Builder

	runes := []rune(fieldName)
	for i, r := range runes {
		isUpper := r >= 'A' && r <= 'Z'
		isLastChar := i == len(runes)-1
		nextIsLower := !isLastChar && runes[i+1] >= 'a' && runes[i+1] <= 'z'

		if isUpper {
			// Split on lowercase-to-upper or acronym-end transitions
			if current.Len() > 0 {
				lastRune := []rune(current.String())[current.Len()-1]
				lastWasLower := lastRune >= 'a' && lastRune <= 'z'
				if lastWasLower || nextIsLower {
					words = append(words, current.String())
					current.Reset()
				}
			}
		}
		current.WriteRune(r)
	}
	if current.Len() > 0 {
		words = append(words, current.String())
	}

	desc := strings.Join(words, " ")
	desc = strings.ToLower(strings.ReplaceAll(desc, "_", " "))

	if len(desc) > 0 {
		desc = strings.ToUpper(string(desc[0])) + desc[1:]
	}

	return fmt.Sprintf("The %s's %s", prefix, desc)
}

// Replaces alias placeholders in input using context values
func Substitute(input string, ctx *Context) string {
	if !strings.Contains(input, "{{") {
		return input
	}

	if ctx == nil {
		ctx = NewContext()
	}
	ctx.populateComputed()

	type subSource struct {
		prefix string
		value  any
	}

	// Match longer prefixes first so server.config precedes server
	sources := []subSource{
		{"host", ctx.Host},
		{"config", ctx.Config},
		{"server.config", ctx.ServerProperties},
		{"server", ctx.Server},
		{"module", ctx.Module},
	}

	result := input
	for _, src := range sources {
		if v := reflect.ValueOf(src.value); v.IsValid() && !v.IsNil() {
			result = substituteNestedPaths(result, v.Elem(), src.prefix)
		}
	}

	if len(ctx.Modules) > 0 {
		result = substituteModuleReferences(result, ctx.Modules)
	}

	return result
}

// Resolves dotted alias paths under a given prefix
func substituteNestedPaths(input string, val reflect.Value, prefix string) string {
	result := input
	pattern := "{{" + prefix + "."
	prefixSegments := len(strings.Split(prefix, "."))

	for strings.Contains(result, pattern) {
		start := strings.Index(result, pattern)
		if start == -1 {
			break
		}
		end := strings.Index(result[start:], "}}")
		if end == -1 {
			break
		}
		end += start + 2

		alias := result[start:end]
		path := alias[2 : len(alias)-2]
		pathParts := strings.Split(path, ".")

		// Require at least one field segment after prefix
		if len(pathParts) <= prefixSegments {
			break
		}
		relativePath := pathParts[prefixSegments:]

		resolved := resolvePath(val, relativePath)
		result = strings.Replace(result, alias, resolved, 1)
	}

	return result
}

// Traverses struct fields and named slices along path
func resolvePath(val reflect.Value, path []string) string {
	if len(path) == 0 {
		return formatValue(val)
	}

	for val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return ""
		}
		val = val.Elem()
	}

	segment := path[0]
	rest := path[1:]

	switch val.Kind() {
	case reflect.Struct:
		fieldVal := getFieldByJSONTag(val, segment)
		if !fieldVal.IsValid() {
			return ""
		}
		return resolvePath(fieldVal, rest)

	case reflect.Slice:
		// Match slice elements by their name field
		for i := 0; i < val.Len(); i++ {
			elem := val.Index(i)
			for elem.Kind() == reflect.Pointer {
				if elem.IsNil() {
					break
				}
				elem = elem.Elem()
			}
			if elem.Kind() != reflect.Struct {
				continue
			}
			name := getFieldValueByJSONName(elem, "name")
			if name == segment {
				return resolvePath(elem, rest)
			}
		}
		return ""

	default:
		return formatValue(val)
	}
}

// Looks up non-secret struct field by JSON tag
func getFieldByJSONTag(val reflect.Value, jsonName string) reflect.Value {
	if val.Kind() != reflect.Struct {
		return reflect.Value{}
	}
	t := val.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if isSecretField(t, field) {
			continue
		}
		jsonTag := field.Tag.Get("json")
		if jsonTag == "" {
			continue
		}
		name := strings.Split(jsonTag, ",")[0]
		if name == jsonName {
			return val.Field(i)
		}
	}
	return reflect.Value{}
}

// Replaces sibling module references in input
func substituteModuleReferences(input string, modules map[string]*v1.Module) string {
	result := input

	for strings.Contains(result, "{{modules.") {
		start := strings.Index(result, "{{modules.")
		if start == -1 {
			break
		}
		end := strings.Index(result[start:], "}}")
		if end == -1 {
			break
		}
		end += start + 2

		alias := result[start:end]
		path := alias[2 : len(alias)-2]
		parts := strings.SplitN(path, ".", 3)

		if len(parts) == 3 {
			moduleName := parts[1]
			fieldName := parts[2]

			if module, ok := modules[moduleName]; ok && module != nil {
				value := getModuleFieldValue(module, fieldName)
				result = strings.Replace(result, alias, value, 1)
				continue
			}
		}

		// Strip unresolved alias to prevent infinite loop
		result = result[:start] + result[end:]
	}

	return result
}

// Resolves a struct or computed field from a module
func getModuleFieldValue(module *v1.Module, field string) string {
	moduleVal := reflect.ValueOf(module).Elem()
	value := getFieldValueByJSONName(moduleVal, field)
	if value != "" {
		return value
	}

	// Handle computed aliases not backed by struct fields
	switch field {
	case "host":
		// Internal Docker DNS container name
		return models.ModuleContainerName(module.Id)
	case "port":
		// Default to first configured container port
		if len(module.Ports) > 0 && module.Ports[0] != nil && module.Ports[0].ContainerPort > 0 {
			return strconv.Itoa(int(module.Ports[0].ContainerPort))
		}
		return "8081"
	}

	return ""
}
