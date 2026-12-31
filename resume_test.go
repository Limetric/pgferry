package main

import "testing"

func TestDiscardChunkRowsSQL(t *testing.T) {
	table := Table{PGName: "events"}
	chunks := planChunks(1, 10, 2)

	tests := []struct {
		name    string
		pending []Chunk
		want    string
	}{
		{
			name:    "contiguous chunks through the last",
			pending: chunks[2:],
			want:    `DELETE FROM "app"."events" WHERE ("id" >= 5 AND "id" <= 10)`,
		},
		{
			name:    "completed chunks between pending ones are kept",
			pending: []Chunk{chunks[0], chunks[1], chunks[3]},
			want:    `DELETE FROM "app"."events" WHERE ("id" >= 1 AND "id" < 5) OR ("id" >= 7 AND "id" < 9)`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := discardChunkRowsSQL("app", table, `"id"`, tt.pending); got != tt.want {
				t.Errorf("discardChunkRowsSQL() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDiscardKeyExpr(t *testing.T) {
	table := Table{Columns: []Column{{SourceName: "id", PGName: "id", DataType: "tinyint", ColumnType: "tinyint(1)", Precision: 3}}}
	key := ChunkKey{SourceColumn: "id", PGColumn: "id"}
	typeMap := defaultTypeMappingConfig()

	for asBoolean, want := range map[bool]string{false: `"id"`, true: `"id"::integer`} {
		typeMap.TinyInt1AsBoolean = asBoolean
		got, err := discardKeyExpr(&mysqlSourceDB{}, table, key, typeMap)
		if err != nil {
			t.Fatalf("discardKeyExpr(tinyint1_as_boolean=%t): %v", asBoolean, err)
		}
		if got != want {
			t.Errorf("discardKeyExpr(tinyint1_as_boolean=%t) = %s, want %s", asBoolean, got, want)
		}
	}
}
