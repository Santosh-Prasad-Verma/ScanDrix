package docdiscovery

import (
	"bytes"
	"fmt"
	"testing"
)

func TestIngestKnowledgeFiles_EnforcesMarkdownAndCaps(t *testing.T) {
	var files []KnowledgeSourceFile
	files = append(files,
		KnowledgeSourceFile{Path: "../escape.md", Content: []byte("# nope")},
		KnowledgeSourceFile{Path: "src/secret.ts", Content: []byte("export const key = 1;")},
		KnowledgeSourceFile{Path: "docs/huge.mdx", Content: bytes.Repeat([]byte("A"), MaxKnowledgeFileBytes+1)},
	)
	for i := 0; i < 100; i++ {
		files = append(files, KnowledgeSourceFile{
			Path:    fmt.Sprintf("docs/guide-%03d.md", i),
			Content: []byte("# Architecture\n\nFollow standard service boundaries."),
		})
	}

	batch := IngestKnowledgeFiles(files, true)
	if batch.FilesIndexed != MaxKnowledgeFilesPerRepo {
		t.Fatalf("expected exactly %d indexed files, got %d", MaxKnowledgeFilesPerRepo, batch.FilesIndexed)
	}
	if len(batch.SkippedFiles) != 7 { // 3 invalid + 4 over 96-file cap
		t.Fatalf("expected 7 skipped entries, got %d: %v", len(batch.SkippedFiles), batch.SkippedFiles)
	}
}

func TestChunkKnowledgeDocument_SplitsAt24KBCap(t *testing.T) {
	p1 := string(bytes.Repeat([]byte("a"), 15000))
	p2 := string(bytes.Repeat([]byte("b"), 15000))
	raw := []byte(p1 + "\n\n" + p2)

	chunks, err := ChunkKnowledgeDocument("docs/arch.md", raw, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if c.ByteSize > MaxKnowledgeChunkBytes || !c.IsPrivateSource {
			t.Fatalf("invalid chunk metadata: %+v", c)
		}
	}
}
