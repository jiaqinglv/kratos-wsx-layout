package biz_test

import (
	"context"
	"testing"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/biz/mocks"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"
)

func TestMockTodoRepo(t *testing.T) {
	ctrl := gomock.NewController(t)
	repo := mocks.NewMockTodoRepo(ctrl)
	id := uuid.New()
	repo.EXPECT().FindByID(gomock.Any(), id).Return(&biz.Todo{ID: id, Title: "mocked"}, nil)
	uc := biz.NewTodoUsecase(repo)
	todo, err := uc.GetTodo(context.Background(), id)
	if err != nil || todo.Title != "mocked" {
		t.Fatalf("GetTodo() = %+v, %v", todo, err)
	}
}
