package usecases_test

import (
	"context"
	"testing"

	"github.com/scandrix/backend/internal/rules/drixy/application/usecases"
	"github.com/scandrix/backend/internal/rules/drixy/domain/contracts"
	"github.com/scandrix/backend/internal/rules/drixy/domain/entities"
)

type nilRulesService struct {
	contracts.IDrixyRulesService
}

func (n *nilRulesService) FindByOrganizationID(context.Context, string) (*entities.DrixyRulesEntity, error) {
	return nil, nil
}

func TestCountRulesByRepository_NilEntityReturnsEmpty(t *testing.T) {
	uc := usecases.NewCountRulesByRepositoryUseCase(&nilRulesService{})
	counts, err := uc.Execute(context.Background(), "195d499e-a3cd-4b8a-8825-87ee75804f8e", nil)
	if err != nil {
		t.Fatalf("expected nil error on empty org rules, got: %v", err)
	}
	if len(counts) != 0 {
		t.Fatalf("expected 0 counts, got %d", len(counts))
	}
}
