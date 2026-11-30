package util

import (
	"k8s.io/client-go/tools/cache"
)

// SharedIndexInformer is a minimal cache.SharedIndexInformer for tests, backed
// by Indexer; unimplemented methods panic via the embedded nil interface.
type SharedIndexInformer struct {
	cache.SharedIndexInformer
	Indexer *Indexer
}

var _ cache.SharedIndexInformer = &SharedIndexInformer{}

func NewSharedIndexInformer() *SharedIndexInformer {
	return &SharedIndexInformer{Indexer: NewIndexer()}
}

func (s *SharedIndexInformer) GetIndexer() cache.Indexer { return s.Indexer }
