# Publish the setup guide

[Middlebird's GitHub Pages site](https://jannosiilbek.github.io/Middlebird/) serves the root of this repository’s `gh-pages` branch. The HTML, skill and plugin manifest are maintained on `main`.

From an up-to-date `main` checkout, build the site and copy it to a temporary checkout of the publishing branch:

```sh
python3 -m unittest discover -s packaging/onboarding
work=$(mktemp -d)
python3 packaging/onboarding/build.py "$work/site"
git clone --single-branch --branch gh-pages https://github.com/jannosiilbek/Middlebird.git "$work/publish"
cp "$work/site/.nojekyll" "$work/site/index.html" "$work/site/carrier-pigeon.webp" "$work/site/architecture.svg" "$work/site/middlebird-setup.zip" "$work/publish/"
git -C "$work/publish" add .nojekyll index.html carrier-pigeon.webp architecture.svg middlebird-setup.zip
git -C "$work/publish" commit -m "Publish setup guide and plugin"
git -C "$work/publish" push origin gh-pages
```

After the Pages deployment finishes, open the guide and verify the download against the build:

```sh
curl -fsSL https://jannosiilbek.github.io/Middlebird/middlebird-setup.zip -o "$work/download.zip"
cmp "$work/site/middlebird-setup.zip" "$work/download.zip"
```

## Illustration

`carrier-pigeon.webp` is an optimized rendering of artwork created with OpenAI’s built-in image generation tool. Generation prompt:

> A mid-century two-ink postal illustration of a single homing pigeon in flight carrying a small folded letter. Wide horizontal composition, full wingspan, flying to the left. Deep pine-green linocut ink with restrained vermilion accents on a plain warm ivory paper background. Bold carved silhouette, expressive feather cuts, no text, no lettering, no border.
