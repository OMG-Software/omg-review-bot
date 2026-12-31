package bot

// orgURL is where the header of the bot's comments links to.
const orgURL = "https://github.com/OMG-Software"

// iconURL is the bot's icon, as the repository's main branch serves it. GitHub
// needs a public address: the bot's own web UI may not have one. Comments
// already posted point here too, so the file has to stay where it is.
const iconURL = "https://raw.githubusercontent.com/OMG-Software/omg-review-bot/main/" + iconPath

const iconPath = "internal/web/static/icon.svg"

// commentHeader starts the review notice and the review: the icon, which is
// the link, and the name. It's a level 2 heading because GitHub draws a line
// under those, which sets the header apart from the text.
const commentHeader = `## <a href="` + orgURL + `"><img src="` + iconURL +
	`" width="32" height="32" align="absmiddle" alt="OMG Software"></a> omg-review-bot` + "\n\n"
