.PHONY: test lint run
test:
	pytest
lint:
	ruff check . && ruff format --check .
run:
	python manage.py migrate && python manage.py runserver 0.0.0.0:8000
