FROM codex-ping:latest

ENV DEBIAN_FRONTEND=noninteractive

CMD ["codex", "-c", "model = \"gpt-5.2\"", "-c", "model_reasoning_effort = \"low\"", "exec", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "ping"]
