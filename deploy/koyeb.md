# Deploy on Koyeb (free instance)

1. **Create Web Service** → **GitHub** → pick the `dragonfly` repo, branch `main`.
2. **Builder:** Dockerfile (path `Dockerfile`, no overrides).
3. **Instance:** Free.
4. **Ports:** `8000`, protocol HTTP, route `/`.
5. **Health check:** HTTP, port `8000`, path `/ping`.
6. **Environment variables:** add everything from `.env.example`. Use **Secrets** for the
   tokens and the client secret. Set `PUBLIC_URL` to the app's address, e.g.
   `https://dragonfly-<you>.koyeb.app`. You'll see it after the first deploy, so update it and redeploy.
7. **Deploy.** Add `https://dragonfly-<you>.koyeb.app/oauth2/callback` to the Google OAuth
   client's redirect URIs (README → "1. Google login").

Koyeb redeploys automatically on every push to `main`. Free instances sleep when idle
and wake on the next request, which takes a few seconds.
