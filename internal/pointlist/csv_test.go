// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0

package pointlist_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nexus-gateway/internal/pointlist"
)

// A trimmed slice of the building-os-e2e-test mvp-pointlist.csv shape.
const sampleCSV = `gateway_id,device_id,point_id,point_name,writable,unit,description,local_id,object_type_bacnet,instance_no_bacnet,device_id_bacnet
GW-SOS-001,SOS-DEV-001,SOS-PT-001,Entrance Temperature,false,C,temp,L-001,analogInput,1,1001
GW-SOS-001,SOS-DEV-001,SOS-PT-002,Entrance Humidity,false,%,humidity,L-002,analogInput,2,1001
GW-SOS-001,SOS-DEV-002,SOS-PT-010,Damper Command,true,,cmd,L-010,binaryOutput,2001,1001
`

func TestLoadCSV_ProjectsBACnetNativeAddress(t *testing.T) {
	entries, err := pointlist.LoadCSV(strings.NewReader(sampleCSV), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 3)

	e := entries[0]
	assert.Equal(t, "bacnet-01", e.ConnectorID)
	assert.Equal(t, "bacnet", e.Protocol)
	// Native address is object_type_bacnet + instance_no_bacnet, NOT the SBCO local_id column.
	assert.Equal(t, "analogInput,1", e.LocalID)
	assert.Equal(t, "SOS-PT-001", e.PointID)
	assert.Equal(t, "C", e.Unit)
	assert.False(t, e.Writable)
	assert.Equal(t, "1001", e.DeviceRef, "the Device instance, not the SBCO equipment name (ADR-0012)")
}

func TestLoadCSV_ParsesWritable(t *testing.T) {
	entries, err := pointlist.LoadCSV(strings.NewReader(sampleCSV), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	assert.Equal(t, "binaryOutput,2001", entries[2].LocalID)
	assert.True(t, entries[2].Writable, "writable=true must be parsed")
}

func TestLoadCSV_SkipsRowsMissingBACnetAddressAndLocalID(t *testing.T) {
	const csv = `point_id,writable,unit,object_type_bacnet,instance_no_bacnet
SOS-PT-001,false,C,analogInput,1
SOS-PT-OPCUA,false,C,,
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 1, "rows without BACnet columns and without local_id are skipped")
	assert.Equal(t, "analogInput,1", entries[0].LocalID)
}

func TestLoadCSV_UsesLocalIDForNonBACnetRows(t *testing.T) {
	const csv = `point_id,writable,unit,local_id,connector_id,protocol
UA-PT-001,false,℃,ns=2;s=PT001,opcua-01,opcua
UA-PT-002,true,,ns=2;s=PT002,opcua-01,opcua
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "fallback-connector"})
	require.NoError(t, err)
	require.Len(t, entries, 2)

	assert.Equal(t, "ns=2;s=PT001", entries[0].LocalID)
	assert.Equal(t, "opcua", entries[0].Protocol)
	assert.Equal(t, "opcua-01", entries[0].ConnectorID)
	assert.Equal(t, "℃", entries[0].Unit)
	assert.False(t, entries[0].Writable)

	assert.Equal(t, "ns=2;s=PT002", entries[1].LocalID)
	assert.True(t, entries[1].Writable)
}

func TestLoadCSV_MixedProtocolsInOnefile(t *testing.T) {
	const csv = `point_id,local_id,connector_id,protocol,object_type_bacnet,instance_no_bacnet,unit
PT001,"analogInput,1001",bacnet-01,bacnet,analogInput,1001,℃
PT101,ns=2;s=PT001,opcua-01,opcua,,,℃
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "default-connector"})
	require.NoError(t, err)
	require.Len(t, entries, 2)

	assert.Equal(t, "analogInput,1001", entries[0].LocalID)
	assert.Equal(t, "bacnet", entries[0].Protocol)
	assert.Equal(t, "bacnet-01", entries[0].ConnectorID)

	assert.Equal(t, "ns=2;s=PT001", entries[1].LocalID)
	assert.Equal(t, "opcua", entries[1].Protocol)
	assert.Equal(t, "opcua-01", entries[1].ConnectorID)
}

func TestLoadCSV_RequiresPointIDColumn(t *testing.T) {
	const csv = `object_type_bacnet,instance_no_bacnet
analogInput,1
`
	_, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.Error(t, err, "missing point_id column must error")
}

func TestLoadCSV_StripsBOMAndSkipsEmptyPointID(t *testing.T) {
	// Leading UTF-8 BOM (Excel export) + a row with a blank point_id.
	const csv = "\ufeffpoint_id,object_type_bacnet,instance_no_bacnet\n" +
		"SOS-PT-001,analogInput,1\n" +
		",analogInput,2\n"
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err, "BOM on the header must not break column matching")
	require.Len(t, entries, 1, "row with empty point_id must be skipped")
	assert.Equal(t, "SOS-PT-001", entries[0].PointID)
}

func TestLoadCSV_DedupesDuplicatePointID(t *testing.T) {
	const csv = `point_id,object_type_bacnet,instance_no_bacnet
SOS-PT-001,analogInput,1
SOS-PT-001,analogInput,99
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 1, "duplicate point_id must collapse to a single entry")
	assert.Equal(t, "analogInput,1", entries[0].LocalID, "first row wins")
}

func TestLoadCSV_ToleratesColumnReordering(t *testing.T) {
	const csv = `instance_no_bacnet,object_type_bacnet,point_id,writable
7,analogValue,SOS-PT-099,true
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "analogValue,7", entries[0].LocalID)
	assert.Equal(t, "SOS-PT-099", entries[0].PointID)
	assert.True(t, entries[0].Writable)
}

// ── CONNECTOR_MAP-based connector_id resolution (issue #50) ────────────────

func TestLoadCSV_ConnectorMap_ResolvesPerProtocolWhenColumnBlank(t *testing.T) {
	const csv = `point_id,local_id,protocol,object_type_bacnet,instance_no_bacnet
PT001,,bacnet,analogInput,1001
PT101,ns=2;s=PT001,opcua,,
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"bacnet": "bacnet-01", "opcua": "opcua-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "bacnet-01", entries[0].ConnectorID)
	assert.Equal(t, "opcua-01", entries[1].ConnectorID)
}

func TestLoadCSV_ConnectorMap_ProtocolMissingFromMap_FallsBackToConnectorID(t *testing.T) {
	const csv = `point_id,local_id,protocol
PT101,ns=2;s=PT001,opcua
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"bacnet": "bacnet-01"}, // no "opcua" entry
	})
	require.NoError(t, err)
	assert.Equal(t, "default-connector", entries[0].ConnectorID)
}

func TestLoadCSV_ConnectorMap_EmptyOrNil_PreservesOldSingleDefaultBehavior(t *testing.T) {
	const csv = `point_id,local_id,protocol,object_type_bacnet,instance_no_bacnet
PT001,,bacnet,analogInput,1001
PT101,ns=2;s=PT001,opcua,,
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "bacnet-01", entries[0].ConnectorID)
	assert.Equal(t, "bacnet-01", entries[1].ConnectorID, "no ConnectorMap → every protocol falls back to ConnectorID")
}

func TestLoadCSV_ExplicitConnectorIDColumn_WinsOverConnectorMapAndConnectorID(t *testing.T) {
	const csv = `point_id,local_id,protocol,connector_id
PT101,ns=2;s=PT001,opcua,custom-connector
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"opcua": "opcua-01"},
	})
	require.NoError(t, err)
	assert.Equal(t, "custom-connector", entries[0].ConnectorID)
}

func TestLoadCSV_ProtocolColumn_CaseInsensitive(t *testing.T) {
	cases := []struct{ raw, wantProto, wantConnID string }{
		{"OPCUA", "opcua", "opcua-01"},
		{"Opcua", "opcua", "opcua-01"},
		{"opcua", "opcua", "opcua-01"},
		{"MQTT", "mqtt", "mqtt-01"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			csv := "point_id,local_id,protocol\nPT-1,ns=2;s=PT1," + tc.raw + "\n"
			entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
				ConnectorID:  "default-connector",
				ConnectorMap: map[string]string{"opcua": "opcua-01", "mqtt": "mqtt-01"},
			})
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, tc.wantProto, entries[0].Protocol, "protocol must be stored normalized to lowercase")
			assert.Equal(t, tc.wantConnID, entries[0].ConnectorID)
		})
	}
}

// ── Protocol inference from local_id shape (no "protocol" column) ──────────

func TestLoadCSV_InfersOPCUAFromNodeIdShapedLocalID(t *testing.T) {
	const csv = `point_id,local_id
UA-PT-001,ns=2;s=PT001
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"opcua": "opcua-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "opcua", entries[0].Protocol)
	assert.Equal(t, "opcua-01", entries[0].ConnectorID)
}

func TestLoadCSV_InfersMQTTFromTopicShapedLocalID(t *testing.T) {
	const csv = `point_id,local_id
MQ-PT-001,sensors/room1/temp
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"mqtt": "mqtt-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "mqtt", entries[0].Protocol)
	assert.Equal(t, "mqtt-01", entries[0].ConnectorID)
}

func TestLoadCSV_UnresolvableLocalID_ProtocolUnknown_FallsBackToConnectorID(t *testing.T) {
	// Neither a "protocol" column nor a local_id shape matching any known
	// pattern (e.g. a bare register number) — must not silently guess wrong;
	// falls back to the plain default rather than a ConnectorMap lookup.
	const csv = `point_id,local_id
MB-PT-001,40001
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"opcua": "opcua-01", "mqtt": "mqtt-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "unknown", entries[0].Protocol)
	assert.Equal(t, "default-connector", entries[0].ConnectorID)
}

func TestLoadCSV_BACnetRow_ProtocolColumnIgnored(t *testing.T) {
	// BACnet stays self-describing via its own columns — an explicit
	// "protocol" column is never consulted for a BACnet-columns row.
	const csv = `point_id,object_type_bacnet,instance_no_bacnet,protocol
PT001,analogInput,1,mqtt
`
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"bacnet": "bacnet-01", "mqtt": "mqtt-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "bacnet", entries[0].Protocol)
	assert.Equal(t, "bacnet-01", entries[0].ConnectorID)
}

// captureLogs routes slog output into a buffer for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestLoadCSV_UnmappedProtocol_WarnsOncePerProtocol(t *testing.T) {
	const csv = `point_id,local_id,protocol
PT1,ns=2;s=A,opcua
PT2,ns=2;s=B,opcua
PT3,ns=2;s=C,opcua
PT4,x/y,mqtt
`
	logs := captureLogs(t)
	_, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"bacnet": "bacnet-01"},
	})
	require.NoError(t, err)
	out := logs.String()
	assert.Equal(t, 1, strings.Count(out, "protocol=opcua"), "3 opcua rows → one warning; got:\n%s", out)
	assert.Equal(t, 1, strings.Count(out, "protocol=mqtt"), out)
	assert.Contains(t, out, "level=WARN")
}

func TestLoadCSV_FallbackWithoutMap_StaysSilent(t *testing.T) {
	const csv = `point_id,local_id,protocol
PT1,ns=2;s=A,opcua
`
	logs := captureLogs(t)
	_, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	assert.NotContains(t, logs.String(), "CONNECTOR_MAP", "empty map = documented single-connector setup")
}

func TestLoadCSV_NoFallbackID_LogsError(t *testing.T) {
	const csv = `point_id,local_id,protocol
PT1,ns=2;s=A,opcua
`
	logs := captureLogs(t)
	_, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{})
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "level=ERROR")
}

func TestLoadCSV_ExplicitConnectorID_NoWarning(t *testing.T) {
	const csv = `point_id,local_id,protocol,connector_id
PT1,ns=2;s=A,opcua,opcua-09
`
	logs := captureLogs(t)
	_, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorMap: map[string]string{"bacnet": "bacnet-01"},
	})
	require.NoError(t, err)
	assert.Empty(t, logs.String())
}

// ── Release points (RI bos:releaseOf, #208) ────────────────────────────────

func TestCSVReleasePointWithoutNativeAddress(t *testing.T) {
	entries, err := pointlist.LoadCSV(strings.NewReader("point_id,writable,release_of\nrelease,true,target\n"),
		pointlist.CSVOptions{ConnectorID: "bacnet-01"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "target", entries[0].ReleaseOf)
	assert.Empty(t, entries[0].LocalID)
	assert.True(t, entries[0].Writable)
}

// A release point has no native address, so its protocol is never inferred and
// it never triggers the unmapped-protocol warnings; ordinary rows are unchanged.
func TestCSVReleasePoint_NoProtocolInferenceOrFallbackWarning(t *testing.T) {
	const csv = `point_id,object_type_bacnet,instance_no_bacnet,writable,release_of
target,analogOutput,1,true,
release,,,true,target
`
	logs := captureLogs(t)
	entries, err := pointlist.LoadCSV(strings.NewReader(csv), pointlist.CSVOptions{
		ConnectorID:  "default-connector",
		ConnectorMap: map[string]string{"bacnet": "bacnet-01"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "bacnet", entries[0].Protocol)
	assert.Empty(t, entries[0].ReleaseOf)
	assert.Equal(t, "target", entries[1].ReleaseOf)
	assert.Empty(t, entries[1].Protocol)
	assert.Empty(t, logs.String())
}
