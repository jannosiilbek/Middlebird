# Publish the setup guide

[Middlebird's GitHub Pages site](https://jannosiilbek.github.io/Middlebird/) serves the root of this repository’s `gh-pages` branch. The HTML, skill and plugin manifest are maintained on `main`.

From an up-to-date `main` checkout, build the site and copy it to a temporary checkout of the publishing branch:

```sh
python3 -m unittest discover -s packaging/onboarding
work=$(mktemp -d)
python3 packaging/onboarding/build.py "$work/site"
git clone --single-branch --branch gh-pages https://github.com/jannosiilbek/Middlebird.git "$work/publish"
cp -R "$work/site/." "$work/publish/"
git -C "$work/publish" add .
git -C "$work/publish" diff --cached --stat
git -C "$work/publish" commit -m "Publish setup guide and plugin"
git -C "$work/publish" push origin gh-pages
```

After the Pages deployment finishes, open the guide and verify the download against the build:

```sh
curl -fsSL https://jannosiilbek.github.io/Middlebird/middlebird-setup.zip -o "$work/download.zip"
cmp "$work/site/middlebird-setup.zip" "$work/download.zip"
```

The pigeon illustration was created with OpenAI image generation.
