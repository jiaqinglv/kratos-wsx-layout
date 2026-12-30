package biz

import "github.com/google/wire"

// ProviderSet 是 biz 层的依赖提供者集合。
var ProviderSet = wire.NewSet(NewTodoUsecase)
