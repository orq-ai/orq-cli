package gitlink

import (
	"encoding/json"
	"strconv"
	"time"
)

const (
	serviceName   = "orq-trace"
	linkEventName = "orq.conversation.link"
	linkSourceGit = "git"
)

type link struct {
	threadID string
	kind     string
	ref      string
}

type otlpValue struct {
	StringValue string `json:"stringValue"`
}

type otlpAttribute struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpRecord struct {
	TimeUnixNano         string          `json:"timeUnixNano"`
	ObservedTimeUnixNano string          `json:"observedTimeUnixNano"`
	SeverityNumber       int             `json:"severityNumber"`
	SeverityText         string          `json:"severityText"`
	Body                 otlpValue       `json:"body"`
	Attributes           []otlpAttribute `json:"attributes"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpScopeLogs struct {
	Scope      otlpScope    `json:"scope"`
	LogRecords []otlpRecord `json:"logRecords"`
}

type otlpResource struct {
	Attributes []otlpAttribute `json:"attributes"`
}

type otlpResourceLogs struct {
	Resource  otlpResource    `json:"resource"`
	ScopeLogs []otlpScopeLogs `json:"scopeLogs"`
}

type otlpLogsRequest struct {
	ResourceLogs []otlpResourceLogs `json:"resourceLogs"`
}

func stringAttribute(key, value string) otlpAttribute {
	return otlpAttribute{Key: key, Value: otlpValue{StringValue: value}}
}

func buildLogsRequest(version, repo, branch string, links []link, now time.Time) ([]byte, error) {
	stamp := strconv.FormatInt(now.UnixNano(), 10)
	records := make([]otlpRecord, 0, len(links))
	for _, l := range links {
		attrs := []otlpAttribute{
			stringAttribute("event.name", linkEventName),
			stringAttribute("gen_ai.conversation.id", l.threadID),
			stringAttribute("orq.link.kind", l.kind),
			stringAttribute("orq.link.ref", l.ref),
			stringAttribute("orq.link.source", linkSourceGit),
		}
		if repo != "" {
			attrs = append(attrs, stringAttribute("vcs.repository.url.full", repo))
		}
		if branch != "" {
			attrs = append(attrs, stringAttribute("vcs.ref.head.name", branch))
		}
		records = append(records, otlpRecord{
			TimeUnixNano:         stamp,
			ObservedTimeUnixNano: stamp,
			SeverityNumber:       9,
			SeverityText:         "INFO",
			Attributes:           attrs,
		})
	}
	return json.Marshal(otlpLogsRequest{ResourceLogs: []otlpResourceLogs{{
		Resource: otlpResource{Attributes: []otlpAttribute{
			stringAttribute("service.name", serviceName),
			stringAttribute("service.version", version),
		}},
		ScopeLogs: []otlpScopeLogs{{Scope: otlpScope{Name: "orq-cli"}, LogRecords: records}},
	}}})
}
