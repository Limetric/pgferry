package main

import "testing"

func TestDiscardChunkRowsSQL(t *testing.T) {
	table := Table{PGName: "events"}
	key := ChunkKey{PGColumn: "id"}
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
			if got := discardChunkRowsSQL("app", table, key, tt.pending); got != tt.want {
				t.Errorf("discardChunkRowsSQL() = %s, want %s", got, tt.want)
			}
		})
	}
}
