package dce

import (
	"fmt"
	"os"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// ReadArrow reads every record batch of <key>.arrow from the one input that has it.
// The caller owns the batches: Release them when done.
func (c *Ctx) ReadArrow(key string) ([]arrow.RecordBatch, error) {
	p, err := c.Find(key + ".arrow")
	if err != nil {
		return nil, err
	}
	return ReadArrowFile(p)
}

// ReadArrowAll reads <key>.arrow from every input that has it (a fan-in), in dependency order:
// one slice of batches per input.
func (c *Ctx) ReadArrowAll(key string) ([][]arrow.RecordBatch, error) {
	var all [][]arrow.RecordBatch
	for _, p := range c.FindAll(key + ".arrow") {
		batches, err := ReadArrowFile(p)
		if err != nil {
			return nil, err
		}
		all = append(all, batches)
	}
	return all, nil
}

// ReadArrowFile reads every record batch of an Arrow IPC file.
func ReadArrowFile(path string) ([]arrow.RecordBatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, err := ipc.NewFileReader(f, ipc.WithAllocator(memory.NewGoAllocator()))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	batches := make([]arrow.RecordBatch, 0, r.NumRecords())
	for i := range r.NumRecords() {
		b, err := r.RecordBatch(i)
		if err != nil {
			return nil, err
		}
		b.Retain() // the reader releases its own reference on Close
		batches = append(batches, b)
	}
	return batches, nil
}

// WriteArrow writes record batches, all with the same schema, to <key>.arrow.
func (c *Ctx) WriteArrow(key string, batches ...arrow.RecordBatch) error {
	if len(batches) == 0 {
		return fmt.Errorf("%s.arrow: no record batches to write", key)
	}
	p, err := c.Path(key + ".arrow")
	if err != nil {
		return err
	}
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	defer f.Close()
	w, err := ipc.NewFileWriter(f, ipc.WithSchema(batches[0].Schema()))
	if err != nil {
		return err
	}
	for _, b := range batches {
		if err := w.Write(b); err != nil {
			return err
		}
	}
	return w.Close()
}
