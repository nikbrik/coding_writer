# Day 32 live PR review demo

Этот минимальный documentation-only change создан для демонстрации автоматического
AI-ревью pull request в GitHub.

Ожидаемый результат: GitHub Action получает реальный diff и changed files,
добавляет RAG-контекст из документации и кода, затем публикует один managed
comment с разделами «Потенциальные баги», «Архитектурные проблемы» и
«Рекомендации».

Runtime-код приложения этим PR не изменяется.
