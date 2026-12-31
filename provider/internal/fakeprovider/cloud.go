package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"

	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// The types of mode cloud-v6 have the shape of ones that ubx's own providers and
// others have (UBI-408): most is in an object, and what an author can set beside
// what the API decides, or only one of the two. fake_mixed has every kind of list.
//
// The API writes a resource as a whole. What it isn't sent and has a default for,
// it gives that default, and what it has none for is gone. Each resource is a JSON
// file in FAKEPROVIDER_STATE_DIR, which a test can change. sent.jsonl there has
// what each apply was sent, without what is null or unknown, and asked.jsonl has
// the prior and the planned state of each as they came, with "(unknown)" for what
// is unknown. read.jsonl has what each read was sent, without what is null. With FAKEPROVIDER_APPLY_MODE=fail nothing is done, and
// with fail-marked the answer says so as one of ubx's own providers does. With
// FAKEPROVIDER_MAKES_KEY the API makes a key for each element of named in a
// fake_mixed that was sent without one.
//
// A plan says that all of the attributes in FAKEPROVIDER_FIXED need a new resource,
// changed or not. The paths are as in metadata.name, with a comma between two. With
// FAKEPROVIDER_PLAN_MODE=refuse a modify is refused, in words that have all that
// was sent, and with fail there is no answer. planned.jsonl has the two states of
// each modify, like asked.jsonl, and calls a line for each schema, configure and
// plan, with the id of the process.
type cloudServerV6 struct {
	tfplugin6.UnimplementedProviderServer
}

type cloudType struct {
	block *tfplugin6.Schema_Block
	// made is what the API decides, whatever it was sent. "*" is each element of a
	// list. number is of the write.
	made func(name string, number int) map[string]any
	// defaults is what it decides if it was sent nothing.
	defaults map[string]any
}

func with(a *tfplugin6.Schema_Attribute, required, optional, computed bool) *tfplugin6.Schema_Attribute {
	a.Required, a.Optional, a.Computed = required, optional, computed
	return a
}

// authors is an attribute that only an author can set, either one that the
// provider can too, only one that the provider can, and needed one that has to be
// set. typ is a cty type, or the name of the nesting of attrs.
func authors(name, typ string, attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Attribute {
	switch typ {
	case "object":
		return nestedAttr(name, tfplugin6.Schema_Object_SINGLE, attrs...)
	case "list":
		return nestedAttr(name, tfplugin6.Schema_Object_LIST, attrs...)
	case "set":
		return nestedAttr(name, tfplugin6.Schema_Object_SET, attrs...)
	}
	return attr(name, typ, false)
}

func either(name, typ string, attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Attribute {
	return with(authors(name, typ, attrs...), false, true, true)
}

func only(name, typ string, attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Attribute {
	return with(authors(name, typ, attrs...), false, false, true)
}

func needed(name, typ string, attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Attribute {
	return with(authors(name, typ, attrs...), true, false, false)
}

const (
	str     = `"string"`
	num     = `"number"`
	boolean = `"bool"`
	strs    = `["list","string"]`
	strMap  = `["map","string"]`
)

func cloudBlock(attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Block {
	return &tfplugin6.Schema_Block{Attributes: attrs}
}

func objectMeta() *tfplugin6.Schema_Attribute {
	return needed("metadata", "object", needed("name", str), either("namespace", str), either("labels", strMap), either("annotations", strMap),
		only("generation", num), only("resourceVersion", str), only("uid", str))
}

func madeMeta(name string, n int) map[string]any {
	return map[string]any{"metadata": map[string]any{"generation": n, "resourceVersion": fmt.Sprint(1000 + n), "uid": "uid-" + name}}
}

type tree = map[string]any

// mixedItem is an element of each kind of list in fake_mixed. note is only an
// author's, and made is the API's if the author says nothing.
func mixedItem(id string) []*tfplugin6.Schema_Attribute {
	return []*tfplugin6.Schema_Attribute{authors(id, str), authors("note", str), either("made", str), either("on", boolean),
		{Name: "token", Type: []byte(str), Optional: true, Sensitive: true},
		{Name: "key", Type: []byte(str), Optional: true, Computed: true, Sensitive: true}}
}

var cloudTypes = map[string]cloudType{
	// Microsoft.Network/virtualNetworks
	"fake_network": {
		block: cloudBlock(only("id", str), only("etag", str), needed("name", str), either("location", str), either("tags", strMap),
			either("properties", "object",
				either("addressSpace", "object", either("addressPrefixes", strs)),
				either("subnets", "list", either("name", str), only("id", str),
					either("properties", "object", either("addressPrefix", str), either("privateEndpointNetworkPolicies", str), only("provisioningState", str))),
				either("enableDdosProtection", boolean), authors("flowTimeoutInMinutes", num),
				only("provisioningState", str), only("resourceGuid", str))),
		made: func(name string, n int) map[string]any {
			return tree{"id": "/networks/" + name, "etag": fmt.Sprintf("W/%d", n), "properties": tree{"provisioningState": "Succeeded", "resourceGuid": "guid-" + name,
				"subnets": tree{"*": tree{"id": "/subnets/x", "properties": tree{"provisioningState": "Succeeded"}}}}}
		},
		defaults: tree{"location": "west", "properties": tree{"enableDdosProtection": false, "subnets": []any{},
			"subnets.*": tree{"properties": tree{"privateEndpointNetworkPolicies": "Disabled"}}}},
	},
	// Microsoft.Storage/storageAccounts
	"fake_storage": {
		block: cloudBlock(only("id", str), needed("name", str), needed("kind", str), needed("sku", "object", needed("name", str), only("tier", str)), either("tags", strMap),
			either("properties", "object", either("accessTier", str), either("minimumTlsVersion", str), either("allowBlobPublicAccess", boolean),
				authors("allowedCopyScope", str),
				either("networkAcls", "object", either("bypass", str), either("defaultAction", str), either("ipRules", "list", either("value", str), either("action", str))),
				only("primaryEndpoints", "object", only("blob", str)), only("creationTime", str))),
		made: func(name string, n int) map[string]any {
			return tree{"id": "/storage/" + name, "sku": tree{"tier": "Standard"},
				"properties": tree{"primaryEndpoints": tree{"blob": "https://" + name + ".example"}, "creationTime": "2027-01-01"}}
		},
		defaults: tree{"properties": tree{"accessTier": "Hot", "minimumTlsVersion": "TLS1_0", "allowBlobPublicAccess": false,
			"networkAcls": tree{"bypass": "AzureServices", "defaultAction": "Allow", "ipRules": []any{}, "ipRules.*": tree{"action": "Allow"}}}},
	},
	// apps/v1 Deployment
	"fake_deployment": {
		block: cloudBlock(objectMeta(), needed("spec", "object", either("replicas", num), either("revisionHistoryLimit", num), either("paused", boolean),
			needed("selector", "object", authors("matchLabels", strMap)),
			either("strategy", "object", either("type", str), either("rollingUpdate", "object", either("maxSurge", str), either("maxUnavailable", str))),
			needed("template", "object", authors("metadata", "object", authors("labels", strMap)),
				needed("spec", "object", either("restartPolicy", str), either("dnsPolicy", str),
					needed("containers", "list", needed("name", str), authors("image", str), either("imagePullPolicy", str), either("terminationMessagePath", str), authors("command", strs),
						authors("env", "list", needed("name", str), authors("value", str)),
						authors("ports", "list", needed("containerPort", num), either("protocol", str), authors("name", str)),
						either("resources", "object", authors("limits", strMap)))))),
			only("status", "object", only("observedGeneration", num), only("replicas", num))),
		made: func(name string, n int) map[string]any {
			m := madeMeta(name, n)
			m["metadata"].(tree)["annotations"] = tree{"deployment.kubernetes.io/revision": fmt.Sprint(n)}
			m["status"] = tree{"observedGeneration": n, "replicas": 1}
			return m
		},
		defaults: tree{"metadata": tree{"namespace": "default"}, "spec": tree{"replicas": 1, "revisionHistoryLimit": 10,
			"strategy": tree{"type": "RollingUpdate", "rollingUpdate": tree{"maxSurge": "25%", "maxUnavailable": "25%"}},
			"template": tree{"spec": tree{"restartPolicy": "Always", "dnsPolicy": "ClusterFirst",
				"containers.*": tree{"imagePullPolicy": "IfNotPresent", "terminationMessagePath": "/dev/termination-log", "resources": tree{}, "ports.*": tree{"protocol": "TCP"}}}}}},
	},
	// v1 Service
	"fake_service": {
		block: cloudBlock(objectMeta(), needed("spec", "object", either("type", str), either("clusterIP", str), either("clusterIPs", strs), either("sessionAffinity", str), authors("selector", strMap),
			authors("externalName", str), authors("ports", "list", authors("name", str), needed("port", num), either("protocol", str), either("targetPort", num), either("nodePort", num)))),
		made: madeMeta,
		defaults: tree{"metadata": tree{"namespace": "default"}, "spec": tree{"type": "ClusterIP", "clusterIP": "10.0.0.7", "clusterIPs": []any{"10.0.0.7"}, "sessionAffinity": "None",
			"ports.*": tree{"protocol": "TCP", "targetPort": 8080}}},
	},
	// GitHub's repository webhook
	"fake_webhook": {
		block: cloudBlock(only("id", num), needed("name", str), either("active", boolean), either("events", strs),
			either("config", "object", either("url", str), either("content_type", str), either("insecure_ssl", str),
				&tfplugin6.Schema_Attribute{Name: "secret", Type: []byte(str), Optional: true, Sensitive: true}),
			only("updated_at", str), only("created_at", str), only("last_response", "object", only("code", num), only("status", str), only("message", str))),
		made: func(name string, n int) map[string]any {
			return tree{"id": 42, "updated_at": fmt.Sprintf("2027-01-01T00:00:%02dZ", n), "created_at": "2027-01-01T00:00:00Z", "last_response": tree{"status": "unused"}}
		},
		defaults: tree{"active": true, "events": []any{"push"}, "config": tree{"content_type": "form", "insecure_ssl": "0"}},
	},
	// v1 Namespace
	"fake_namespace": {
		block: cloudBlock(objectMeta(), either("spec", "object", either("finalizers", strs)), only("status", "object", only("phase", str))),
		made: func(name string, n int) map[string]any {
			m := madeMeta(name, n)
			m["status"] = tree{"phase": "Active"}
			return m
		},
		defaults: tree{"metadata": tree{"namespace": "default", "labels": tree{"kubernetes.io/metadata.name": "b"}}, "spec": tree{"finalizers": []any{"kubernetes"}}},
	},
	// Compute Engine's instance
	"fake_instance": {
		block: cloudBlock(only("id", str), only("status", str), only("fingerprint", str), needed("name", str), needed("machineType", str), either("description", str), either("labels", strMap),
			either("disks", "list", either("boot", boolean), either("source", str), either("deviceName", str), either("mode", str), only("index", num)),
			either("networkInterfaces", "list", either("network", str), either("networkIP", str), either("stackType", str), only("fingerprint", str),
				either("accessConfigs", "list", either("name", str), either("type", str), only("kind", str))),
			either("scheduling", "object", either("onHostMaintenance", str), either("automaticRestart", boolean))),
		made: func(name string, n int) map[string]any {
			return tree{"id": "9001", "status": "RUNNING", "fingerprint": fmt.Sprint("f", n), "disks": tree{"*": tree{"index": 0}},
				"networkInterfaces": tree{"*": tree{"fingerprint": "nic", "accessConfigs": tree{"*": tree{"kind": "compute#accessConfig"}}}}}
		},
		defaults: tree{"disks.*": tree{"deviceName": "persistent-disk-0", "mode": "READ_WRITE"}, "networkInterfaces.*": tree{"networkIP": "10.0.0.2", "stackType": "IPV4_ONLY",
			"accessConfigs.*": tree{"name": "external-nat", "type": "ONE_TO_ONE_NAT"}}, "scheduling": tree{"onHostMaintenance": "MIGRATE", "automaticRestart": true}},
	},
	// A bucket of Cloud Storage, and of S3
	"fake_bucket": {
		block: cloudBlock(only("id", str), only("metageneration", num), needed("name", str), either("location", str), either("storageClass", str), either("tags", "list", needed("key", str), needed("value", str)),
			either("versioning", "object", either("status", str)),
			either("encryption", "object", either("rules", "list", either("algorithm", str), either("bucketKeyEnabled", boolean)))),
		made: func(name string, n int) map[string]any { return tree{"id": "bucket-" + name, "metageneration": n} },
		defaults: tree{"location": "US", "storageClass": "STANDARD",
			"encryption": tree{"rules": []any{tree{"algorithm": "AES256", "bucketKeyEnabled": false}}}},
	},
	// AWS::SQS::Queue
	"fake_queue": {
		block: cloudBlock(only("arn", str), only("url", str), needed("name", str), either("visibilityTimeout", num), either("messageRetentionPeriod", num), either("delaySeconds", num),
			either("sqsManagedSseEnabled", boolean), either("redrivePolicy", "object", either("deadLetterTargetArn", str), either("maxReceiveCount", num))),
		made: func(name string, n int) map[string]any {
			return tree{"arn": "arn-" + name, "url": "https://" + name + ".example"}
		},
		defaults: tree{"visibilityTimeout": 30, "messageRetentionPeriod": 345600, "delaySeconds": 0, "sqsManagedSseEnabled": true},
	},
	// Cloudflare's DNS record
	"fake_record": {
		block: cloudBlock(only("id", str), only("modified_on", str), only("proxiable", boolean), only("meta", "object", only("source", str)), needed("name", str), needed("type", str), needed("content", str),
			either("ttl", num), either("proxied", boolean), either("tags", strs), either("settings", "object", either("ipv4_only", boolean), either("ipv6_only", boolean))),
		made: func(name string, n int) map[string]any {
			return tree{"id": "r1", "modified_on": fmt.Sprintf("2027-01-01T00:00:%02dZ", n), "proxiable": true, "meta": tree{"source": "primary"}}
		},
		defaults: tree{"ttl": 1, "proxied": false, "tags": []any{}, "settings": tree{"ipv4_only": false, "ipv6_only": false}},
	},
	// GitHub's repository
	"fake_repository": {
		block: cloudBlock(only("id", num), only("updated_at", str), only("full_name", str), only("owner", "object", only("login", str), only("id", num)), needed("name", str), either("description", str), either("private", boolean),
			either("has_issues", boolean), either("default_branch", str), either("topics", strs),
			either("security_and_analysis", "object", either("secret_scanning", "object", either("status", str)))),
		made: func(name string, n int) map[string]any {
			return tree{"id": 7, "updated_at": fmt.Sprintf("2027-01-01T00:00:%02dZ", n), "full_name": "acme/" + name, "owner": tree{"login": "acme", "id": 1}}
		},
		defaults: tree{"private": false, "has_issues": true, "default_branch": "main", "topics": []any{}, "security_and_analysis": tree{"secret_scanning": tree{"status": "disabled"}}},
	},
	// Datadog's monitor
	"fake_monitor": {
		block: cloudBlock(only("id", num), only("modified", str), only("creator", "object", only("handle", str)), needed("name", str), needed("type", str), needed("query", str), either("message", str), either("tags", strs), either("priority", num),
			either("options", "object", either("include_tags", boolean), either("new_host_delay", num), either("notify_audit", boolean), either("thresholds", "object", either("critical", num), either("warning", num)))),
		made: func(name string, n int) map[string]any {
			return tree{"id": 11, "modified": fmt.Sprintf("2027-01-01T00:00:%02dZ", n), "creator": tree{"handle": "me"}}
		},
		defaults: tree{"message": "", "tags": []any{}, "options": tree{"include_tags": true, "new_host_delay": 300, "notify_audit": false, "thresholds": tree{"critical": 90}}},
	},
	// DigitalOcean's droplet. It has no request to change one, so a test says with
	// FAKEPROVIDER_FIXED that all of it is fixed.
	"fake_droplet": {
		block: cloudBlock(only("id", num), only("status", str), only("networks", "object", only("v4", "list", only("ip_address", str), only("type", str))), needed("name", str), needed("size", str), needed("image", str),
			either("region", str), either("vpc_uuid", str), either("tags", strs), authors("user_data", str)),
		made: func(name string, n int) map[string]any {
			return tree{"id": 3, "status": "active", "networks": tree{"v4": []any{tree{"ip_address": "192.0.2.9", "type": "public"}}}}
		},
		defaults: tree{"region": "nyc3", "vpc_uuid": "0d", "tags": []any{}},
	},
	"fake_mixed": {
		block: cloudBlock(only("id", str), needed("name", str), authors("note", str), either("zone", str),
			either("options", "object", authors("note", str), either("size", num), either("on", boolean), authors("token", str), only("arn", str)),
			either("keys", strMap), authors("labels", strMap),
			either("named", "list", mixedItem("name")...), either("plain", "list", mixedItem("text")...), either("bag", "set", mixedItem("text")...)),
		made: func(name string, n int) map[string]any {
			return tree{"id": "mixed-" + name, "options": tree{"arn": "arn-" + name}}
		},
		defaults: tree{"zone": "z1", "options": tree{"size": 3}, "keys": tree{},
			"named.*": tree{"made": "#", "on": false}, "plain.*": tree{"made": "#", "on": false}, "bag.*": tree{"made": "bag", "on": false}},
	},
}

func (t cloudType) ty() cty.Type { return cty.Object(attrTypes(t.block.Attributes)) }

func (cloudServerV6) GetProviderSchema(context.Context, *tfplugin6.GetProviderSchema_Request) (*tfplugin6.GetProviderSchema_Response, error) {
	out := &tfplugin6.GetProviderSchema_Response{Provider: &tfplugin6.Schema{Block: cloudBlock(
		&tfplugin6.Schema_Attribute{Name: "token", Type: []byte(str), Optional: true, Sensitive: true})}, ResourceSchemas: map[string]*tfplugin6.Schema{}}
	for name, t := range cloudTypes {
		out.ResourceSchemas[name] = &tfplugin6.Schema{Version: 1, Block: t.block}
	}
	return out, called("schema")
}

func called(what string) error { return appendLine("calls", fmt.Sprintf("%s %d", what, os.Getpid())) }

func (cloudServerV6) ConfigureProvider(context.Context, *tfplugin6.ConfigureProvider_Request) (*tfplugin6.ConfigureProvider_Response, error) {
	return &tfplugin6.ConfigureProvider_Response{}, called("configure")
}

func (cloudServerV6) PlanResourceChange(_ context.Context, req *tfplugin6.PlanResourceChange_Request) (*tfplugin6.PlanResourceChange_Response, error) {
	applying.Lock()
	defer applying.Unlock()
	t := cloudTypes[req.TypeName]
	out := &tfplugin6.PlanResourceChange_Response{PlannedState: req.ProposedNewState}
	if planned, err := decodeCloud(t, req.ProposedNewState.GetMsgpack()); err != nil || planned == nil {
		return out, err
	}
	if err := errors.Join(called("plan"), appendAsked("planned.jsonl", t, req.PriorState.GetMsgpack(), req.ProposedNewState.GetMsgpack())); err != nil {
		return nil, err
	}
	switch os.Getenv("FAKEPROVIDER_PLAN_MODE") {
	case "fail":
		return nil, errors.New("fakeprovider: no answer")
	case "refuse":
		planned, err := decodeCloud(t, req.ProposedNewState.GetMsgpack())
		if err != nil {
			return nil, err
		}
		return &tfplugin6.PlanResourceChange_Response{Diagnostics: []*tfplugin6.Diagnostic{{
			Severity: tfplugin6.Diagnostic_ERROR, Summary: "can't be changed yet", Detail: fmt.Sprint(planned)}}}, nil
	}
	for _, path := range strings.Split(os.Getenv("FAKEPROVIDER_FIXED"), ",") {
		if path == "" {
			continue
		}
		at := &tfplugin6.AttributePath{}
		for _, name := range strings.Split(path, ".") {
			at.Steps = append(at.Steps, &tfplugin6.AttributePath_Step{Selector: &tfplugin6.AttributePath_Step_AttributeName{AttributeName: name}})
		}
		out.RequiresReplace = append(out.RequiresReplace, at)
	}
	return out, nil
}

func (cloudServerV6) ReadResource(_ context.Context, req *tfplugin6.ReadResource_Request) (*tfplugin6.ReadResource_Response, error) {
	t := cloudTypes[req.TypeName]
	sent, err := decodeCloud(t, req.CurrentState.GetMsgpack())
	if err != nil {
		return nil, err
	}
	line, err := json.Marshal(withoutNulls(sent))
	if err != nil {
		return nil, err
	}
	if err := appendLine("read.jsonl", string(line)); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(cloudPath(req.TypeName, cloudName(sent)))
	if os.IsNotExist(err) {
		return &tfplugin6.ReadResource_Response{}, nil
	}
	if err != nil {
		return nil, err
	}
	var held map[string]any
	if err := decimal.Unmarshal(raw, &held); err != nil {
		return nil, err
	}
	out, err := encodeCloud(t, held)
	return &tfplugin6.ReadResource_Response{NewState: out}, err
}

func (cloudServerV6) ApplyResourceChange(_ context.Context, req *tfplugin6.ApplyResourceChange_Request) (*tfplugin6.ApplyResourceChange_Response, error) {
	applying.Lock()
	defer applying.Unlock()
	t := cloudTypes[req.TypeName]
	planned, err := decodeCloud(t, req.PlannedState.GetMsgpack())
	if err != nil {
		return nil, err
	}
	if planned != nil {
		if err := appendAsked("asked.jsonl", t, req.PriorState.GetMsgpack(), req.PlannedState.GetMsgpack()); err != nil {
			return nil, err
		}
	}
	if mode := os.Getenv("FAKEPROVIDER_APPLY_MODE"); mode == "fail" || mode == "fail-marked" {
		out := &tfplugin6.ApplyResourceChange_Response{Diagnostics: []*tfplugin6.Diagnostic{{
			Severity: tfplugin6.Diagnostic_ERROR, Summary: "the request was refused", Detail: "fakeprovider: nothing was done"}}}
		if mode == "fail-marked" {
			out.Private = []byte(`{"ubx":{"sent":false}}`)
		}
		return out, nil
	}
	if planned == nil {
		prior, err := decodeCloud(t, req.PriorState.GetMsgpack())
		if err != nil {
			return nil, err
		}
		return &tfplugin6.ApplyResourceChange_Response{}, os.Remove(cloudPath(req.TypeName, cloudName(prior)))
	}
	held, _ := withoutNulls(planned).(map[string]any)
	line, err := json.Marshal(held)
	if err != nil {
		return nil, err
	}
	before, err := os.ReadFile(filepath.Join(fakeProviderStateDir(), "sent.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	number := 1
	for _, c := range before {
		if c == '\n' {
			number++
		}
	}
	if err := appendLine("sent.jsonl", string(line)); err != nil {
		return nil, err
	}
	name := cloudName(held)
	fillCloud(held, t.defaults, false, "")
	if os.Getenv("FAKEPROVIDER_MAKES_KEY") != "" {
		fillEach(held["named"], map[string]any{"key": "Made-up-key-#"}, false)
	}
	fillCloud(held, t.made(name, number), true, "")
	raw, err := json.Marshal(held)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(cloudPath(req.TypeName, name), raw, 0o644); err != nil {
		return nil, err
	}
	if os.Getenv("FAKEPROVIDER_APPLY_MODE") == "apply-then-fail" {
		return &tfplugin6.ApplyResourceChange_Response{Diagnostics: []*tfplugin6.Diagnostic{{
			Severity: tfplugin6.Diagnostic_ERROR, Summary: "the request failed", Detail: "fakeprovider: nobody knows whether it went through"}}}, nil
	}
	out, err := encodeCloud(t, held)
	return &tfplugin6.ApplyResourceChange_Response{NewState: out}, err
}

// appendAsked notes the two states of a change in file.
func appendAsked(file string, t cloudType, prior, planned []byte) error {
	asked := map[string]any{}
	for name, raw := range map[string][]byte{"prior": prior, "planned": planned} {
		v, err := ctymsgpack.Unmarshal(raw, t.ty())
		if err != nil {
			return err
		}
		asked[name] = asCame(v)
	}
	line, err := json.Marshal(asked)
	if err != nil {
		return err
	}
	return appendLine(file, string(line))
}

// asCame is v with "(unknown)" for what is unknown.
func asCame(v cty.Value) any {
	ty := v.Type()
	switch {
	case !v.IsKnown():
		return "(unknown)"
	case v.IsNull():
		return nil
	case ty == cty.String:
		return v.AsString()
	case ty == cty.Bool:
		return v.True()
	case ty == cty.Number:
		return json.Number(v.AsBigFloat().Text('f', -1))
	case ty.IsObjectType(), ty.IsMapType():
		out := map[string]any{}
		for k, el := range v.AsValueMap() {
			out[k] = asCame(el)
		}
		return out
	}
	out := []any{}
	for _, el := range v.AsValueSlice() {
		out = append(out, asCame(el))
	}
	return out
}

func cloudName(state map[string]any) string {
	if meta, ok := state["metadata"].(map[string]any); ok {
		return fmt.Sprint(meta["name"])
	}
	return fmt.Sprint(state["name"])
}

func cloudPath(typeName, name string) string {
	return filepath.Join(fakeProviderStateDir(), typeName+"-"+name+".json")
}

// withoutNulls is v without the attributes that are null.
func withoutNulls(v any) any {
	switch v := v.(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, el any) bool { return el == nil })
		for k, el := range v {
			v[k] = withoutNulls(el)
		}
	case []any:
		for i, el := range v {
			v[i] = withoutNulls(el)
		}
	}
	return v
}

// fillCloud puts from into held, where held has nothing, or everywhere with over.
// The value under "name.*" or "name" and "*" goes into each element of the list
// name. "#" in a value is what tells an element apart: its name or text.
func fillCloud(held, from map[string]any, over bool, id string) {
	for k, v := range from {
		if list, ok := cutStar(k); ok {
			fillEach(held[list], v.(map[string]any), over)
			continue
		}
		in, isObject := v.(map[string]any)
		if each, ok := in["*"].(map[string]any); ok {
			fillEach(held[k], each, over)
			continue
		}
		if isObject {
			inner, ok := held[k].(map[string]any)
			if !ok {
				inner = map[string]any{}
				held[k] = inner
			}
			fillCloud(inner, in, over, id)
			continue
		}
		if s, ok := v.(string); ok && id != "" {
			v = replaceHash(s, id)
		}
		if _, there := held[k]; over || !there {
			held[k] = v
		}
	}
}

func fillEach(list any, from map[string]any, over bool) {
	l, _ := list.([]any)
	for _, el := range l {
		m, _ := el.(map[string]any)
		id := m["name"]
		if id == nil {
			id = m["text"]
		}
		fillCloud(m, from, over, fmt.Sprint(id))
	}
}

func cutStar(k string) (string, bool) {
	if len(k) > 2 && k[len(k)-2:] == ".*" {
		return k[:len(k)-2], true
	}
	return "", false
}

func replaceHash(s, id string) string {
	if len(s) > 0 && s[len(s)-1] == '#' {
		return s[:len(s)-1] + "of-" + id
	}
	return s
}

func decodeCloud(t cloudType, raw []byte) (map[string]any, error) {
	v, err := ctymsgpack.Unmarshal(raw, t.ty())
	if err != nil {
		return nil, fmt.Errorf("fakeprovider: decode: %w", err)
	}
	if v.IsNull() {
		return nil, nil
	}
	b, err := ctyjson.Marshal(cty.UnknownAsNull(v), t.ty())
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, decimal.Unmarshal(b, &out)
}

// encodeCloud is state with a null for every attribute that it doesn't have, as a
// real provider's answer is.
func encodeCloud(t cloudType, state map[string]any) (*tfplugin6.DynamicValue, error) {
	b, err := json.Marshal(allOf(t.block.Attributes, state))
	if err != nil {
		return nil, err
	}
	v, err := ctyjson.Unmarshal(b, t.ty())
	if err != nil {
		return nil, err
	}
	raw, err := ctymsgpack.Marshal(v, t.ty())
	return &tfplugin6.DynamicValue{Msgpack: raw}, err
}

func allOf(attrs []*tfplugin6.Schema_Attribute, state map[string]any) map[string]any {
	out := map[string]any{}
	for _, a := range attrs {
		v := state[a.Name]
		if a.NestedType != nil {
			switch held := v.(type) {
			case map[string]any:
				v = allOf(a.NestedType.Attributes, held)
			case []any:
				all := make([]any, len(held))
				for i, el := range held {
					m, _ := el.(map[string]any)
					all[i] = allOf(a.NestedType.Attributes, m)
				}
				v = all
			}
		}
		out[a.Name] = v
	}
	return out
}
