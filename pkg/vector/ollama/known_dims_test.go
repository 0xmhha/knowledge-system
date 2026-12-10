package ollama

import "testing"

func TestValidateTargetDim(t *testing.T) {
	const nativeDim = 2560

	if err := validateTargetDim("qwen3-embedding:4b", 0, nativeDim); err != nil {
		t.Fatalf("target 0 should be valid: %v", err)
	}
	if err := validateTargetDim("qwen3-embedding:4b", 1024, nativeDim); err != nil {
		t.Fatalf("1024 is a known dim for 4b: %v", err)
	}
	if err := validateTargetDim("qwen3-embedding:4b", 777, nativeDim); err == nil {
		t.Fatalf("777 is not a known dim — expected error")
	}
	if err := validateTargetDim("qwen3-embedding:4b", 4096, nativeDim); err == nil {
		t.Fatalf("4096 > native — expected error")
	}
	if err := validateTargetDim("bge-large-en-v1.5", 512, 1024); err != nil {
		t.Fatalf("non-MRL model should not restrict dims: %v", err)
	}
}

func TestDefaultsAndRegistry(t *testing.T) {
	if DefaultModel != "qwen3-embedding:0.6b" {
		t.Fatalf("DefaultModel = %q", DefaultModel)
	}
	if RecommendedHighPrecisionModel != "qwen3-embedding:4b" {
		t.Fatalf("RecommendedHighPrecisionModel = %q", RecommendedHighPrecisionModel)
	}
	if RecommendedHighPrecisionDim != 512 {
		t.Fatalf("RecommendedHighPrecisionDim = %d", RecommendedHighPrecisionDim)
	}
	if QueryInstruct(DefaultModel) == "" {
		t.Fatal("expected non-empty QueryInstruct for default qwen3 model")
	}
	if QueryInstruct("bge-m3") != "" {
		t.Fatal("expected empty QueryInstruct for symmetric bge-m3 model")
	}
}
